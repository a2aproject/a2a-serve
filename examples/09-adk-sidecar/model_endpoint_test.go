package adksidecar_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/genai"

	adksidecar "github.com/a2aproject/a2a-serve/examples/09-adk-sidecar"
)

func TestModelEndpointCallbacksAndGuardrail(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		sawBeforeModel string
		sawAfterText   string
	)
	cbPlugin, err := plugin.New(plugin.Config{
		Name: "model-cbs",
		BeforeModelCallback: func(_ agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
			mu.Lock()
			sawBeforeModel = req.Model
			mu.Unlock()
			if len(req.Contents) > 0 && len(req.Contents[0].Parts) > 0 && req.Contents[0].Parts[0].Text == "rewrite me" {
				req.Contents[0].Parts[0].Text = "rewritten by callback"
			}
			return nil, nil
		},
		AfterModelCallback: func(_ agent.Context, resp *model.LLMResponse, _ error) (*model.LLMResponse, error) {
			if resp != nil && resp.Content != nil && len(resp.Content.Parts) > 0 {
				mu.Lock()
				sawAfterText = resp.Content.Parts[0].Text
				mu.Unlock()
				if resp.Content.Parts[0].Text == "from fake llm" {
					return &model.LLMResponse{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{{Text: "replaced by after_model"}},
						},
					}, nil
				}
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("plugin.New() error = %v, want nil", err)
	}

	guardrail, err := adksidecar.NewGuardrailPlugin(adksidecar.GuardrailConfig{})
	if err != nil {
		t.Fatalf("NewGuardrailPlugin() error = %v, want nil", err)
	}
	backend := startTestBackend(t)

	llm := &fakeADKModel{name: "gemini-3.5-flash-lite", reply: "from fake llm"}
	coder, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:    "coder",
		Backend: backend,
		Model:   llm,
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent() error = %v, want nil", err)
	}
	noModelAgent, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:    "nomodel",
		Backend: backend,
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent(nomodel) error = %v, want nil", err)
	}

	backend.RegisterInvocation("ctx-m", newTestInvocationContext(t, "ctx-m", coder, guardrail.Plugin(), cbPlugin), coder)
	backend.RegisterInvocation("ctx-nomodel", newTestInvocationContext(t, "ctx-nomodel", noModelAgent, guardrail.Plugin(), cbPlugin), noModelAgent)
	t.Cleanup(func() {
		backend.UnregisterInvocation("coder", "ctx-m")
		backend.UnregisterInvocation("nomodel", "ctx-nomodel")
	})

	status, _, _ := postJSON(t, backend.ModelURL("coder"), map[string]string{
		adksidecar.HeaderToken:   backend.HostToken(),
		adksidecar.HeaderContext: "ctx-unknown",
	}, map[string]any{"model": "m", "contents": []any{}})
	if status != http.StatusForbidden {
		t.Fatalf("POST /a/coder/model unknown context status = %d, want 403", status)
	}

	status, _, _ = postJSON(t, backend.ModelURL("nomodel"), map[string]string{
		adksidecar.HeaderToken:   backend.HostToken(),
		adksidecar.HeaderContext: "ctx-nomodel",
	}, map[string]any{"model": "m", "contents": []any{}})
	if status != http.StatusInternalServerError {
		t.Fatalf("POST /a/nomodel/model without model.LLM status = %d, want 500", status)
	}

	status, _, body := postJSON(t, backend.ModelURL("coder"), map[string]string{
		adksidecar.HeaderToken:    backend.HostToken(),
		adksidecar.HeaderContext:  "ctx-m",
		adksidecar.HeaderTask:     "task-1",
		adksidecar.HeaderProvider: "anthropic",
	}, map[string]any{
		"model":  "claude-sonnet-4-5",
		"stream": false,
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": "rewrite me"}}},
		},
		"config": map[string]any{
			"systemInstruction": map[string]any{"parts": []map[string]any{{"text": "be concise"}}},
			"maxOutputTokens":   256,
		},
	})
	if status != http.StatusOK {
		t.Fatalf("POST /a/coder/model status = %d, want 200 (body=%s)", status, string(body))
	}
	var gotResp genai.GenerateContentResponse
	if err := json.Unmarshal(body, &gotResp); err != nil {
		t.Fatalf("json.Unmarshal(GenerateContentResponse) error = %v", err)
	}
	if len(gotResp.Candidates) != 1 || gotResp.Candidates[0].Content == nil || len(gotResp.Candidates[0].Content.Parts) != 1 || gotResp.Candidates[0].Content.Parts[0].Text != "replaced by after_model" {
		t.Fatalf("POST /a/coder/model response = %s, want replaced by after_model", string(body))
	}
	if gotResp.UsageMetadata == nil || gotResp.UsageMetadata.TotalTokenCount != 15 {
		t.Fatalf("POST /a/coder/model usageMetadata = %+v, want TotalTokenCount=15", gotResp.UsageMetadata)
	}

	llm.mu.Lock()
	reqs := slices.Clone(llm.requests)
	llm.mu.Unlock()
	if len(reqs) != 1 {
		t.Fatalf("len(fakeADKModel.requests) = %d, want 1", len(reqs))
	}
	if got := reqs[0].Contents[0].Parts[0].Text; got != "rewritten by callback" {
		t.Fatalf("ADK model.LLM received text = %q, want %q", got, "rewritten by callback")
	}
	if reqs[0].Config == nil || reqs[0].Config.MaxOutputTokens != 256 || reqs[0].Config.SystemInstruction == nil {
		t.Fatalf("ADK model.LLM received config = %+v, want systemInstruction + maxOutputTokens=256", reqs[0].Config)
	}

	mu.Lock()
	gotBeforeModel, gotAfterText := sawBeforeModel, sawAfterText
	mu.Unlock()
	if gotBeforeModel != "gemini-3.5-flash-lite" || gotAfterText != "from fake llm" {
		t.Fatalf("callbacks saw model=%q text=%q, want %q / %q", gotBeforeModel, gotAfterText, "gemini-3.5-flash-lite", "from fake llm")
	}

	status, _, blockedBody := postJSON(t, backend.ModelURL("coder"), map[string]string{
		adksidecar.HeaderToken:    backend.HostToken(),
		adksidecar.HeaderContext:  "ctx-m",
		adksidecar.HeaderTask:     "task-2",
		adksidecar.HeaderProvider: "gemini",
	}, map[string]any{
		"model":  "gemini-3.5-flash-lite",
		"stream": true,
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]any{{"text": "please trigger BLOCK_MODEL_CALL"}}},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("blocked POST /a/coder/model status = %d, want 200 (body=%s)", status, string(blockedBody))
	}
	if !strings.Contains(string(blockedBody), "Blocked by GuardrailPlugin") {
		t.Fatalf("blocked POST /a/coder/model body = %s, want GuardrailPlugin message", string(blockedBody))
	}
	llm.mu.Lock()
	afterBlockCount := len(llm.requests)
	llm.mu.Unlock()
	if afterBlockCount != 1 {
		t.Fatalf("fakeADKModel called %d times after blocked request, want 1", afterBlockCount)
	}

	events := backend.ModelEvents()
	if len(events) != 3 || events[0].Agent != "nomodel" || events[1].Agent != "coder" || events[1].Provider != "anthropic" || events[1].BlockedByCallback || events[2].Agent != "coder" || !events[2].BlockedByCallback {
		t.Fatalf("Backend.ModelEvents() = %+v, want nomodel(500), coder/anthropic(200), coder/blocked(200)", events)
	}
}

type streamingFakeADKModel struct {
	name          string
	chunk1Sent    chan struct{}
	releaseChunk2 chan struct{}
	mu            sync.Mutex
	sawStream     []bool
}

func (f *streamingFakeADKModel) Name() string { return f.name }

func (f *streamingFakeADKModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (f *streamingFakeADKModel) GenerateContent(ctx context.Context, _ *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	f.mu.Lock()
	f.sawStream = append(f.sawStream, stream)
	f.mu.Unlock()
	return func(yield func(*model.LLMResponse, error) bool) {
		if !yield(&model.LLMResponse{
			Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{Text: "hello "}},
			},
			Partial:      true,
			ModelVersion: f.name,
		}, nil) {
			return
		}
		close(f.chunk1Sent)
		select {
		case <-f.releaseChunk2:
		case <-ctx.Done():
			return
		}
		if !yield(&model.LLMResponse{
			Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{Text: "world"}},
			},
			Partial:      true,
			ModelVersion: f.name,
		}, nil) {
			return
		}
		// ADK's StreamingResponseAggregator emits a trailing non-partial summary
		// with aggregated content + finish metadata; /model must not duplicate the text.
		yield(&model.LLMResponse{
			Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{Text: "hello world"}},
			},
			Partial:      false,
			TurnComplete: true,
			FinishReason: genai.FinishReasonStop,
			ModelVersion: f.name,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     7,
				CandidatesTokenCount: 3,
				TotalTokenCount:      10,
			},
		}, nil)
	}
}

func TestModelEndpointStreamingSSE(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		seen []string
	)
	cbPlugin, err := plugin.New(plugin.Config{
		Name: "stream-cbs",
		AfterModelCallback: func(_ agent.Context, resp *model.LLMResponse, _ error) (*model.LLMResponse, error) {
			if resp != nil && resp.Content != nil && len(resp.Content.Parts) > 0 {
				txt := resp.Content.Parts[0].Text
				mu.Lock()
				seen = append(seen, txt)
				mu.Unlock()
				if txt == "hello " {
					return &model.LLMResponse{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{{Text: "hi "}},
						},
					}, nil
				}
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("plugin.New() error = %v, want nil", err)
	}

	backend := startTestBackend(t)
	llm := &streamingFakeADKModel{
		name:          "gemini-3.5-flash-lite",
		chunk1Sent:    make(chan struct{}),
		releaseChunk2: make(chan struct{}),
	}
	coder, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:    "coder",
		Backend: backend,
		Model:   llm,
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent() error = %v, want nil", err)
	}
	backend.RegisterInvocation("ctx-sse", newTestInvocationContext(t, "ctx-sse", coder, cbPlugin), coder)
	t.Cleanup(func() { backend.UnregisterInvocation("coder", "ctx-sse") })

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, backend.ModelURL("coder"), strings.NewReader(`{
		"model":"gemini-3.5-flash-lite",
		"stream":true,
		"contents":[{"role":"user","parts":[{"text":"hi"}]}]
	}`))
	if err != nil {
		t.Fatalf("http.NewRequest() error = %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adksidecar.HeaderToken, backend.HostToken())
	req.Header.Set(adksidecar.HeaderContext, "ctx-sse")
	req.Header.Set(adksidecar.HeaderProvider, "gemini")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http.Do() error = %v", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("resp.Body.Close() error = %v", err)
		}
	}()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("POST /a/coder/model stream = %d %q, want 200 text/event-stream", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	<-llm.chunk1Sent
	br := bufio.NewReader(resp.Body)
	firstLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("reading first SSE line error = %v", err)
	}
	if !strings.Contains(firstLine, `"hi "`) {
		t.Fatalf("first SSE line = %q, want replaced chunk %q", firstLine, `"hi "`)
	}
	close(llm.releaseChunk2)

	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("io.ReadAll(rest) error = %v", err)
	}
	restStr := string(rest)
	if !strings.Contains(restStr, `"world"`) || !strings.Contains(restStr, `"STOP"`) || !strings.Contains(restStr, `"totalTokenCount":10`) {
		t.Fatalf("rest of SSE stream = %q, want world + STOP + usage", restStr)
	}
	if strings.Contains(restStr, "hello world") {
		t.Fatalf("SSE stream duplicated aggregated summary: %q", restStr)
	}

	llm.mu.Lock()
	gotStream := slices.Clone(llm.sawStream)
	llm.mu.Unlock()
	if diff := cmp.Diff([]bool{true}, gotStream); diff != "" {
		t.Fatalf("GenerateContent stream flags wrong result (-want +got) diff = %s", diff)
	}

	mu.Lock()
	gotSeen := slices.Clone(seen)
	mu.Unlock()
	if diff := cmp.Diff([]string{"hello ", "world"}, gotSeen); diff != "" {
		t.Fatalf("AfterModelCallback chunks wrong result (-want +got) diff = %s", diff)
	}
}

func TestModelEndpointPerAgentIsolationSameSession(t *testing.T) {
	t.Parallel()

	backend := startTestBackend(t)
	coderLLM := &fakeADKModel{name: "gemini-coder", reply: "reply from coder"}
	reviewerLLM := &fakeADKModel{name: "gemini-reviewer", reply: "reply from reviewer"}

	var (
		mu              sync.Mutex
		coderCBCount    int
		reviewerCBCount int
	)
	coder, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:    "coder",
		Backend: backend,
		Model:   coderLLM,
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{
			func(_ agent.Context, _ *model.LLMRequest) (*model.LLMResponse, error) {
				mu.Lock()
				coderCBCount++
				mu.Unlock()
				return nil, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent(coder) error = %v, want nil", err)
	}
	reviewer, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:    "reviewer",
		Backend: backend,
		Model:   reviewerLLM,
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{
			func(_ agent.Context, _ *model.LLMRequest) (*model.LLMResponse, error) {
				mu.Lock()
				reviewerCBCount++
				mu.Unlock()
				return nil, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent(reviewer) error = %v, want nil", err)
	}

	const sharedCtx = "ctx-shared"
	backend.RegisterInvocation(sharedCtx, newTestInvocationContext(t, sharedCtx, coder), coder)
	backend.RegisterInvocation(sharedCtx, newTestInvocationContext(t, sharedCtx, reviewer), reviewer)
	t.Cleanup(func() {
		backend.UnregisterInvocation("coder", sharedCtx)
		backend.UnregisterInvocation("reviewer", sharedCtx)
	})

	callModel := func(agentName string) (int, string) {
		t.Helper()
		status, _, body := postJSON(t, backend.ModelURL(agentName), map[string]string{
			adksidecar.HeaderToken:    backend.HostToken(),
			adksidecar.HeaderContext:  sharedCtx,
			adksidecar.HeaderProvider: "gemini",
		}, map[string]any{
			"model":    "ignored",
			"stream":   false,
			"contents": []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
		})
		if status != http.StatusOK {
			return status, string(body)
		}
		var resp genai.GenerateContentResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("json.Unmarshal(GenerateContentResponse) error = %v", err)
		}
		return status, resp.Candidates[0].Content.Parts[0].Text
	}

	if status, text := callModel("coder"); status != http.StatusOK || text != "reply from coder" {
		t.Fatalf("POST /a/coder/model = (%d, %q), want (200, %q)", status, text, "reply from coder")
	}
	if status, text := callModel("reviewer"); status != http.StatusOK || text != "reply from reviewer" {
		t.Fatalf("POST /a/reviewer/model = (%d, %q), want (200, %q)", status, text, "reply from reviewer")
	}
	if status, _ := callModel("unknown"); status != http.StatusForbidden {
		t.Fatalf("POST /a/unknown/model status = %d, want 403", status)
	}

	backend.UnregisterInvocation("coder", sharedCtx)
	if status, _ := callModel("coder"); status != http.StatusForbidden {
		t.Fatalf("POST /a/coder/model after unregister status = %d, want 403", status)
	}
	if status, text := callModel("reviewer"); status != http.StatusOK || text != "reply from reviewer" {
		t.Fatalf("POST /a/reviewer/model while coder unregistered = (%d, %q), want (200, %q)", status, text, "reply from reviewer")
	}

	mu.Lock()
	gotCounts := []int{coderCBCount, reviewerCBCount}
	mu.Unlock()
	if diff := cmp.Diff([]int{1, 2}, gotCounts); diff != "" {
		t.Fatalf("BeforeModelCallback counts wrong result (-want +got) diff = %s", diff)
	}

	var gotAgents []string
	for _, ev := range backend.ModelEvents() {
		gotAgents = append(gotAgents, ev.Agent)
	}
	if diff := cmp.Diff([]string{"coder", "reviewer", "reviewer"}, gotAgents); diff != "" {
		t.Fatalf("Backend.ModelEvents() agents wrong result (-want +got) diff = %s", diff)
	}
}
