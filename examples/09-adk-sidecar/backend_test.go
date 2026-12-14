package adksidecar_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"iter"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/artifact"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	adksidecar "github.com/a2aproject/a2a-serve/examples/09-adk-sidecar"
)

type testInvocationContext struct {
	agent.InvocationContext
	ctx  context.Context
	sess session.Session
	ag   agent.Agent
	id   string
}

func newTestInvocationContext(t *testing.T, contextID string, ag agent.Agent, plugins ...*plugin.Plugin) agent.InvocationContext {
	t.Helper()
	ctx := context.Background()
	svc := session.InMemoryService()
	created, err := svc.Create(ctx, &session.CreateRequest{
		AppName:   "dev",
		UserID:    "u1",
		SessionID: contextID,
	})
	if err != nil {
		t.Fatalf("sessionService.Create() error = %v, want nil", err)
	}
	if len(plugins) > 0 {
		ctx = contextWithRunnerPlugins(t, plugins)
	}
	return &testInvocationContext{
		ctx:  ctx,
		sess: created.Session,
		ag:   ag,
		id:   "inv-" + contextID,
	}
}

func contextWithRunnerPlugins(t *testing.T, plugins []*plugin.Plugin) context.Context {
	t.Helper()
	var captured context.Context
	captureAgent, err := agent.New(agent.Config{
		Name: "capture",
		Run: func(ic agent.InvocationContext) iter.Seq2[*session.Event, error] {
			return func(yield func(*session.Event, error) bool) {
				captured = context.WithoutCancel(ic)
				ev := session.NewEvent(ic, ic.InvocationID())
				ev.Author = "capture"
				ev.Content = genai.NewContentFromText("ok", genai.RoleModel)
				yield(ev, nil)
			}
		},
	})
	if err != nil {
		t.Fatalf("agent.New(capture) error = %v", err)
	}
	sessSvc := session.InMemoryService()
	r, err := runner.New(runner.Config{
		AppName:        "capture",
		Agent:          captureAgent,
		SessionService: sessSvc,
		PluginConfig:   runner.PluginConfig{Plugins: plugins},
	})
	if err != nil {
		t.Fatalf("runner.New(capture) error = %v", err)
	}
	created, err := sessSvc.Create(t.Context(), &session.CreateRequest{
		AppName: "capture",
		UserID:  "u1",
	})
	if err != nil {
		t.Fatalf("sessionService.Create(capture) error = %v", err)
	}
	for _, err := range r.Run(t.Context(), "u1", created.Session.ID(), genai.NewContentFromText("init", genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			t.Fatalf("runner.Run(capture) error = %v", err)
		}
	}
	if captured == nil {
		t.Fatal("capture agent did not record runner context")
	}
	return captured
}

func (c *testInvocationContext) Deadline() (time.Time, bool)     { return c.ctx.Deadline() }
func (c *testInvocationContext) Done() <-chan struct{}           { return c.ctx.Done() }
func (c *testInvocationContext) Err() error                      { return c.ctx.Err() }
func (c *testInvocationContext) Value(key any) any               { return c.ctx.Value(key) }
func (c *testInvocationContext) Agent() agent.Agent              { return c.ag }
func (c *testInvocationContext) Artifacts() agent.Artifacts      { return nil }
func (c *testInvocationContext) Memory() agent.Memory            { return nil }
func (c *testInvocationContext) Session() session.Session        { return c.sess }
func (c *testInvocationContext) InvocationID() string            { return c.id }
func (c *testInvocationContext) Branch() string                  { return "" }
func (c *testInvocationContext) IsolationScope() string          { return "" }
func (c *testInvocationContext) UserContent() *genai.Content     { return nil }
func (c *testInvocationContext) RunConfig() *agent.RunConfig     { return &agent.RunConfig{} }
func (c *testInvocationContext) EndInvocation()                  {}
func (c *testInvocationContext) Ended() bool                     { return false }
func (c *testInvocationContext) ResumedInput(string) (any, bool) { return nil, false }
func (c *testInvocationContext) WithContext(ctx context.Context) agent.InvocationContext {
	cp := *c
	cp.ctx = ctx
	return &cp
}
func (c *testInvocationContext) WithICDelta(*agent.InvocationContextDelta) agent.InvocationContext {
	return c
}

func startTestBackend(t *testing.T) *adksidecar.A2AServeBackend {
	t.Helper()
	b, err := adksidecar.NewBackend(adksidecar.BackendConfig{
		Workspace: adksidecar.NewSessionWorkspace("workspace", 0),
	})
	if err != nil {
		t.Fatalf("NewBackend() error = %v, want nil", err)
	}
	if err := b.Start("127.0.0.1:0"); err != nil {
		t.Fatalf("Backend.Start() error = %v, want nil", err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Errorf("Backend.Close() error = %v", err)
		}
	})
	return b
}

func doHTTP(t *testing.T, method, url string, headers map[string]string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("http.NewRequest(%s %s) error = %v", method, url, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http.Do(%s %s) error = %v", method, url, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("resp.Body.Close() error = %v", err)
		}
	}()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll() error = %v", err)
	}
	return resp.StatusCode, resp.Header, data
}

func postJSON(t *testing.T, url string, headers map[string]string, payload any) (int, http.Header, []byte) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return doHTTP(t, http.MethodPost, url, headers, body)
}

func decodeJSONMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	out := make(map[string]any)
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("json.Unmarshal(%q) error = %v", string(data), err)
	}
	return out
}

func TestControlEndpointsNeedHostToken(t *testing.T) {
	t.Parallel()
	backend := startTestBackend(t)

	urls := []string{
		backend.ToolsURL("coder"),
		backend.ModelURL("coder"),
		backend.WorkspaceURL() + "/stat?path=.",
	}
	badHeaders := []map[string]string{
		{},
		{adksidecar.HeaderToken: "wrong"},
	}
	for _, u := range urls {
		for _, hdrs := range badHeaders {
			status, _, _ := doHTTP(t, http.MethodGet, u, hdrs, nil)
			if status != http.StatusUnauthorized {
				t.Fatalf("GET %s with %v status = %d, want %d", u, hdrs, status, http.StatusUnauthorized)
			}
		}
	}

	status, _, body := doHTTP(t, http.MethodGet, backend.WorkspaceURL()+"/stat?path=.", map[string]string{
		adksidecar.HeaderToken: backend.HostToken(),
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /workspace/stat status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
}

func TestMCPToolsAndHooks(t *testing.T) {
	t.Parallel()
	guardrail, err := adksidecar.NewGuardrailPlugin(adksidecar.GuardrailConfig{})
	if err != nil {
		t.Fatalf("NewGuardrailPlugin() error = %v", err)
	}
	backend := startTestBackend(t)
	store := adksidecar.NewDeploymentStore()
	tools, err := adksidecar.DefaultADKTools(store)
	if err != nil {
		t.Fatalf("DefaultADKTools() error = %v", err)
	}
	coder, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:    "coder",
		Backend: backend,
		Tools:   tools,
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent() error = %v", err)
	}
	backend.RegisterInvocation("ctx-1", newTestInvocationContext(t, "ctx-1", coder, guardrail.Plugin()), coder)
	t.Cleanup(func() { backend.UnregisterInvocation("coder", "ctx-1") })

	baseHeaders := func(extra map[string]string) map[string]string {
		h := map[string]string{
			"Accept":               "application/json, text/event-stream",
			"Content-Type":         "application/json",
			adksidecar.HeaderToken: backend.HostToken(),
		}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}

	toolsURL := backend.ToolsURL("coder")
	status, hdrs, body := postJSON(t, toolsURL, baseHeaders(map[string]string{
		adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		"Mcp-Protocol-Version":  "2026-07-28",
		"Mcp-Method":            "server/discover",
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "server/discover",
		"params": map[string]any{
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
				"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "test", "version": "1.0"},
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("server/discover status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	if sid := hdrs.Get("Mcp-Session-Id"); sid != "" {
		t.Fatalf("server/discover returned unexpected Mcp-Session-Id %q on stateless endpoint", sid)
	}
	discoverJSON := decodeJSONMap(t, body)
	caps := discoverJSON["result"].(map[string]any)["capabilities"].(map[string]any)
	exp := caps["experimental"].(map[string]any)
	gotHooks := exp[adksidecar.HooksCapability]
	wantHooks := map[string]any{"beforeTool": true, "afterTool": true}
	if diff := cmp.Diff(wantHooks, gotHooks); diff != "" {
		t.Fatalf("server/discover experimental hooks wrong result (-want +got) diff = %s", diff)
	}

	sessionHeaders := func(extra map[string]string) map[string]string {
		h := baseHeaders(extra)
		h["Mcp-Protocol-Version"] = "2025-06-18"
		return h
	}

	status, _, body = postJSON(t, toolsURL, sessionHeaders(map[string]string{
		adksidecar.HeaderOrigin: "sandbox",
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/list status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	listed := decodeJSONMap(t, body)["result"].(map[string]any)["tools"].([]any)
	gotNames := make([]string, 0, len(listed))
	for _, item := range listed {
		gotNames = append(gotNames, item.(map[string]any)["name"].(string))
	}
	slices.Sort(gotNames)
	wantNames := []string{"deploy_service", "echo", "get_deployment_policy"}
	if diff := cmp.Diff(wantNames, gotNames); diff != "" {
		t.Fatalf("tools/list wrong result (-want +got) diff = %s", diff)
	}

	status, _, body = postJSON(t, toolsURL, sessionHeaders(map[string]string{
		adksidecar.HeaderOrigin:  "sandbox",
		adksidecar.HeaderContext: "ctx-unknown",
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      30,
		"method":  "tools/call",
		"params":  map[string]any{"name": "get_deployment_policy", "arguments": map[string]any{"service": "payments"}},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/call unknown context status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); !isErr {
		t.Fatalf("tools/call unknown context isError = %v, want true (body=%s)", isErr, string(body))
	}

	status, _, body = postJSON(t, toolsURL, sessionHeaders(map[string]string{
		adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      31,
		"method":  "hooks/beforeTool",
		"params": map[string]any{
			"context": "ctx-1",
			"task":    "task-1",
			"call":    map[string]any{"id": "policy-1", "kind": "other", "title": "host_get_deployment_policy", "mcp": "host.get_deployment_policy"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("hooks/beforeTool get_deployment_policy status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}

	status, _, body = postJSON(t, toolsURL, sessionHeaders(map[string]string{
		adksidecar.HeaderOrigin:   "sandbox",
		adksidecar.HeaderContext:  "ctx-1",
		adksidecar.HeaderCall:     "policy-1",
		adksidecar.HeaderApproval: adksidecar.ApprovalOnce,
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "get_deployment_policy", "arguments": map[string]any{"service": "payments"}},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/call get_deployment_policy status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	contentText := decodeJSONMap(t, body)["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	policyOut := decodeJSONMap(t, []byte(contentText))
	if reqCanary, _ := policyOut["require_canary"].(bool); !reqCanary {
		t.Fatalf("get_deployment_policy require_canary = %v, want true", reqCanary)
	}

	status, _, body = postJSON(t, toolsURL, sessionHeaders(map[string]string{
		adksidecar.HeaderOrigin: "sandbox",
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "hooks/beforeTool",
		"params":  map[string]any{"context": "c", "task": "t", "call": map[string]any{"id": "1", "kind": "execute", "command": "ls"}},
	})
	if errObj, _ := decodeJSONMap(t, body)["error"].(map[string]any); errObj == nil {
		t.Fatalf("spoofed hooks/beforeTool status = %d body = %s, want JSON-RPC error", status, string(body))
	}

	beforeCases := []struct {
		name         string
		id           int
		call         map[string]any
		wantDecision string
	}{
		{
			name:         "allow safe shell command",
			id:           5,
			call:         map[string]any{"id": "1", "kind": "execute", "command": "ls"},
			wantDecision: "allow",
		},
		{
			name:         "ask for require_confirmation tool",
			id:           51,
			call:         map[string]any{"id": "3", "kind": "other", "title": "host_deploy_service", "mcp": "host.deploy_service"},
			wantDecision: "ask",
		},
		{
			name:         "deny dangerous rm command",
			id:           6,
			call:         map[string]any{"id": "2", "kind": "execute", "command": "rm -rf /tmp/x"},
			wantDecision: "deny",
		},
	}
	for _, tc := range beforeCases {
		status, _, body := postJSON(t, toolsURL, sessionHeaders(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      tc.id,
			"method":  "hooks/beforeTool",
			"params":  map[string]any{"context": "ctx-1", "task": "task-1", "call": tc.call},
		})
		if status != http.StatusOK {
			t.Fatalf("%s: status = %d, want %d (body=%s)", tc.name, status, http.StatusOK, string(body))
		}
		gotDecision := decodeJSONMap(t, body)["result"].(map[string]any)["decision"].(string)
		if gotDecision != tc.wantDecision {
			t.Fatalf("%s: decision = %q, want %q", tc.name, gotDecision, tc.wantDecision)
		}
	}

	status, _, body = postJSON(t, toolsURL, sessionHeaders(map[string]string{
		adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "hooks/afterTool",
		"params":  map[string]any{"context": "ctx-1", "task": "task-1", "call": map[string]any{"id": "1", "status": "completed"}},
	})
	if status != http.StatusOK {
		t.Fatalf("hooks/afterTool status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}

	status, _, body = postJSON(t, toolsURL, baseHeaders(map[string]string{
		adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		"Mcp-Protocol-Version":  "2026-07-28",
		"Mcp-Method":            "hooks/afterTool",
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "hooks/afterTool",
		"params": map[string]any{
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
			"context": "ctx-1",
			"task":    "task-1",
			"call":    map[string]any{"id": "1", "status": "completed"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("hooks/afterTool 2026-07-28 status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}

	status, _, body = postJSON(t, toolsURL, baseHeaders(map[string]string{
		adksidecar.HeaderOrigin: "sandbox",
		"Mcp-Protocol-Version":  "2025-03-26",
	}), []map[string]any{{
		"jsonrpc": "2.0",
		"id":      99,
		"method":  "hooks/beforeTool",
		"params":  map[string]any{"context": "ctx-1", "task": "task-1", "call": map[string]any{"id": "batch-forged", "mcp": "host.deploy_service"}},
	}})
	if status == http.StatusOK && !strings.Contains(string(body), `"error"`) {
		t.Fatalf("batched hooks/beforeTool from sandbox status = %d body = %s, want error", status, string(body))
	}

	if got := len(backend.HookEvents()); got != 6 {
		t.Fatalf("len(Backend.HookEvents()) = %d, want 6", got)
	}
	if got := len(guardrail.ToolResults()); got != 3 {
		t.Fatalf("len(GuardrailPlugin.ToolResults()) = %d, want 3", got)
	}
	if got := guardrail.ToolResults()[0].Tool; got != "get_deployment_policy" {
		t.Fatalf("GuardrailPlugin.ToolResults()[0].Tool = %q, want %q", got, "get_deployment_policy")
	}
}

func TestPerAgentMCPToolIsolation(t *testing.T) {
	t.Parallel()
	backend := startTestBackend(t)

	allTools, err := adksidecar.DefaultADKTools(adksidecar.NewDeploymentStore())
	if err != nil {
		t.Fatalf("DefaultADKTools() error = %v, want nil", err)
	}
	var echoTool, policyTool, deployTool tool.Tool
	for _, tl := range allTools {
		switch tl.Name() {
		case "echo":
			echoTool = tl
		case "get_deployment_policy":
			policyTool = tl
		case "deploy_service":
			deployTool = tl
		}
	}

	coder, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:    "coder",
		Backend: backend,
		Tools:   []tool.Tool{policyTool, deployTool},
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent(coder) error = %v, want nil", err)
	}
	reviewer, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:    "reviewer",
		Backend: backend,
		Tools:   []tool.Tool{echoTool},
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent(reviewer) error = %v, want nil", err)
	}
	backend.RegisterInvocation("ctx-coder", newTestInvocationContext(t, "ctx-coder", coder), coder)
	backend.RegisterInvocation("ctx-reviewer", newTestInvocationContext(t, "ctx-reviewer", reviewer), reviewer)
	t.Cleanup(func() {
		backend.UnregisterInvocation("coder", "ctx-coder")
		backend.UnregisterInvocation("reviewer", "ctx-reviewer")
	})

	initMCP := func(agentName string) (string, func(map[string]string) map[string]string) {
		t.Helper()
		u := backend.ToolsURL(agentName)
		base := func(extra map[string]string) map[string]string {
			h := map[string]string{
				"Accept":               "application/json, text/event-stream",
				"Content-Type":         "application/json",
				adksidecar.HeaderToken: backend.HostToken(),
			}
			for k, v := range extra {
				h[k] = v
			}
			return h
		}
		status, _, body := postJSON(t, u, base(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": agentName, "version": "1.0"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("POST %s initialize status = %d, want %d (body=%s)", u, status, http.StatusOK, string(body))
		}
		sessionHdrs := func(extra map[string]string) map[string]string {
			h := base(extra)
			h["Mcp-Protocol-Version"] = "2025-06-18"
			return h
		}
		status, _, body = postJSON(t, u, sessionHdrs(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"method":  "notifications/initialized",
		})
		if status != http.StatusAccepted {
			t.Fatalf("POST %s notifications/initialized status = %d, want %d (body=%s)", u, status, http.StatusAccepted, string(body))
		}
		return u, sessionHdrs
	}

	status, _, _ := postJSON(t, backend.ToolsURL("unknown"), map[string]string{
		"Accept":               "application/json, text/event-stream",
		"Content-Type":         "application/json",
		adksidecar.HeaderToken: backend.HostToken(),
	}, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	if status != http.StatusBadRequest {
		t.Fatalf("POST /a/unknown/mcp status = %d, want %d", status, http.StatusBadRequest)
	}

	coderURL, coderHdrs := initMCP("coder")
	reviewerURL, reviewerHdrs := initMCP("reviewer")

	listTools := func(u string, hdrs map[string]string) []string {
		t.Helper()
		status, _, body := postJSON(t, u, hdrs, map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/list",
			"params":  map[string]any{},
		})
		if status != http.StatusOK {
			t.Fatalf("POST %s tools/list status = %d, want %d (body=%s)", u, status, http.StatusOK, string(body))
		}
		raw := decodeJSONMap(t, body)["result"].(map[string]any)["tools"].([]any)
		names := make([]string, 0, len(raw))
		for _, item := range raw {
			names = append(names, item.(map[string]any)["name"].(string))
		}
		slices.Sort(names)
		return names
	}

	if diff := cmp.Diff([]string{"deploy_service", "get_deployment_policy"}, listTools(coderURL, coderHdrs(map[string]string{adksidecar.HeaderOrigin: "sandbox"}))); diff != "" {
		t.Fatalf("coder tools/list wrong result (-want +got) diff = %s", diff)
	}
	if diff := cmp.Diff([]string{"echo"}, listTools(reviewerURL, reviewerHdrs(map[string]string{adksidecar.HeaderOrigin: "sandbox"}))); diff != "" {
		t.Fatalf("reviewer tools/list wrong result (-want +got) diff = %s", diff)
	}

	status, _, body := postJSON(t, reviewerURL, reviewerHdrs(map[string]string{
		adksidecar.HeaderOrigin:  "sandbox",
		adksidecar.HeaderContext: "ctx-reviewer",
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "deploy_service", "arguments": map[string]any{"service": "payments", "version": "v2"}},
	})
	if status != http.StatusOK {
		t.Fatalf("reviewer tools/call deploy_service status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	resp := decodeJSONMap(t, body)
	if _, hasErr := resp["error"]; !hasErr {
		t.Fatalf("reviewer tools/call deploy_service response = %v, want JSON-RPC error", resp)
	}

	status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
		adksidecar.HeaderOrigin:  "sandbox",
		adksidecar.HeaderContext: "ctx-reviewer",
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params":  map[string]any{"name": "get_deployment_policy", "arguments": map[string]any{"service": "payments"}},
	})
	if status != http.StatusOK {
		t.Fatalf("cross-agent context tools/call status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); !isErr {
		t.Fatalf("cross-agent context tools/call isError = %v, want true (body=%s)", isErr, string(body))
	}

	status, _, body = postJSON(t, reviewerURL, reviewerHdrs(map[string]string{
		adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      50,
		"method":  "hooks/beforeTool",
		"params": map[string]any{
			"context": "ctx-reviewer",
			"task":    "task-1",
			"call":    map[string]any{"id": "echo-1", "kind": "other", "title": "host_echo", "mcp": "host.echo"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("reviewer hooks/beforeTool echo status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}

	status, _, body = postJSON(t, reviewerURL, reviewerHdrs(map[string]string{
		adksidecar.HeaderOrigin:   "sandbox",
		adksidecar.HeaderContext:  "ctx-reviewer",
		adksidecar.HeaderCall:     "echo-1",
		adksidecar.HeaderApproval: adksidecar.ApprovalOnce,
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params":  map[string]any{"name": "echo", "arguments": map[string]any{"text": "hi reviewer"}},
	})
	if status != http.StatusOK {
		t.Fatalf("reviewer tools/call echo status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	gotEcho := decodeJSONMap(t, body)["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if gotEcho != "host echo: hi reviewer" {
		t.Fatalf("reviewer tools/call echo = %q, want %q", gotEcho, "host echo: hi reviewer")
	}

	status, _, body = postJSON(t, reviewerURL, reviewerHdrs(map[string]string{
		adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
	}), map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "hooks/beforeTool",
		"params": map[string]any{
			"context": "ctx-reviewer",
			"task":    "task-1",
			"call":    map[string]any{"id": "1", "kind": "other", "title": "host_deploy_service", "mcp": "host.deploy_service"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("reviewer hooks/beforeTool status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	if got := decodeJSONMap(t, body)["result"].(map[string]any)["decision"]; got != "allow" {
		t.Fatalf("reviewer hooks/beforeTool decision = %v, want %q", got, "allow")
	}
}

func TestHostToolCallbacksAndNoTitleMatching(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var beforeTools []string
	var afterTools []string
	var seenSandboxArgs map[string]any
	var seenBeforeArgs map[string]any
	var seenAfterResult map[string]any

	cbPlugin, err := plugin.New(plugin.Config{
		Name: "host-tool-cbs",
		BeforeToolCallback: func(_ agent.Context, tl tool.Tool, args map[string]any) (map[string]any, error) {
			mu.Lock()
			beforeTools = append(beforeTools, tl.Name())
			mu.Unlock()
			if tl.Name() == "execute" {
				mu.Lock()
				seenSandboxArgs = map[string]any{"command": args["command"], "cwd": args["cwd"]}
				mu.Unlock()
				return nil, nil
			}
			if tl.Name() != "echo" {
				return nil, nil
			}
			mu.Lock()
			seenBeforeArgs = map[string]any{"text": args["text"]}
			mu.Unlock()
			if args["text"] == "shortcircuit" {
				return map[string]any{"result": "short-circuited by beforeTool"}, nil
			}
			args["text"] = "edited:" + args["text"].(string)
			return nil, nil
		},
		AfterToolCallback: func(_ agent.Context, tl tool.Tool, _ map[string]any, result map[string]any, _ error) (map[string]any, error) {
			mu.Lock()
			afterTools = append(afterTools, tl.Name())
			mu.Unlock()
			if tl.Name() != "echo" {
				return nil, nil
			}
			mu.Lock()
			seenAfterResult = result
			mu.Unlock()
			if result["result"] == "host echo: edited:replace-me" {
				return map[string]any{"result": "replaced by afterTool"}, nil
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("plugin.New() error = %v, want nil", err)
	}

	backend := startTestBackend(t)
	tools, err := adksidecar.DefaultADKTools(adksidecar.NewDeploymentStore())
	if err != nil {
		t.Fatalf("DefaultADKTools() error = %v, want nil", err)
	}
	coder, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:    "coder",
		Backend: backend,
		Tools:   tools,
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent() error = %v, want nil", err)
	}
	backend.RegisterInvocation("ctx-cb", newTestInvocationContext(t, "ctx-cb", coder, cbPlugin), coder)
	t.Cleanup(func() { backend.UnregisterInvocation("coder", "ctx-cb") })

	toolsURL := backend.ToolsURL("coder")
	baseHdrs := map[string]string{
		"Accept":                "application/json, text/event-stream",
		"Content-Type":          "application/json",
		adksidecar.HeaderToken:  backend.HostToken(),
		adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
	}
	status, _, body := postJSON(t, toolsURL, baseHdrs, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1.0"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("initialize status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	sessionHdrs := func(origin, ctxID string) map[string]string {
		h := map[string]string{
			"Accept":                "application/json, text/event-stream",
			"Content-Type":          "application/json",
			adksidecar.HeaderToken:  backend.HostToken(),
			adksidecar.HeaderOrigin: origin,
			"Mcp-Protocol-Version":  "2025-06-18",
		}
		if ctxID != "" {
			h[adksidecar.HeaderContext] = ctxID
		}
		return h
	}
	status, _, body = postJSON(t, toolsURL, sessionHdrs(adksidecar.OriginSidecar, ""), map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if status != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d, want %d (body=%s)", status, http.StatusAccepted, string(body))
	}

	// Shell command containing "echo" in its title must resolve to "execute", not host tool "echo",
	// and forward call.input directly as BeforeToolCallback args.
	status, _, body = postJSON(t, toolsURL, sessionHdrs(adksidecar.OriginSidecar, ""), map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "hooks/beforeTool",
		"params": map[string]any{
			"context": "ctx-cb",
			"task":    "task-1",
			"call": map[string]any{
				"id":      "sh-1",
				"kind":    "execute",
				"title":   "echo hi > f",
				"command": "echo hi > f",
				"input":   map[string]any{"command": "echo hi > f", "cwd": "/work"},
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("hooks/beforeTool shell echo status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	if got := decodeJSONMap(t, body)["result"].(map[string]any)["decision"]; got != "allow" {
		t.Fatalf("hooks/beforeTool shell echo decision = %v, want %q", got, "allow")
	}

	// Host tool hooks must not invoke before/after tool callbacks (callADKTool runs them).
	status, _, body = postJSON(t, toolsURL, sessionHdrs(adksidecar.OriginSidecar, ""), map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "hooks/beforeTool",
		"params": map[string]any{
			"context": "ctx-cb",
			"task":    "task-1",
			"call":    map[string]any{"id": "m-1", "kind": "other", "title": "host_echo", "mcp": "host.echo"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("hooks/beforeTool host.echo status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}

	// tools/call runs beforeTool (mutating args) and afterTool (replacing result).
	callHdrs := sessionHdrs("sandbox", "ctx-cb")
	callHdrs[adksidecar.HeaderCall] = "m-1"
	callHdrs[adksidecar.HeaderApproval] = adksidecar.ApprovalOnce
	status, _, body = postJSON(t, toolsURL, callHdrs, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params":  map[string]any{"name": "echo", "arguments": map[string]any{"text": "replace-me"}},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/call echo status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	gotText := decodeJSONMap(t, body)["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if gotText != "replaced by afterTool" {
		t.Fatalf("tools/call echo result = %q, want %q", gotText, "replaced by afterTool")
	}

	status, _, body = postJSON(t, toolsURL, sessionHdrs(adksidecar.OriginSidecar, ""), map[string]any{
		"jsonrpc": "2.0",
		"id":      40,
		"method":  "hooks/afterTool",
		"params": map[string]any{
			"context": "ctx-cb",
			"task":    "task-1",
			"call":    map[string]any{"id": "m-1", "kind": "other", "title": "host_echo", "mcp": "host.echo", "status": "completed"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("hooks/afterTool host.echo status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}

	// Short-circuit in BeforeToolCallback skips tool execution and returns callback result.
	status, _, body = postJSON(t, toolsURL, sessionHdrs(adksidecar.OriginSidecar, ""), map[string]any{
		"jsonrpc": "2.0",
		"id":      41,
		"method":  "hooks/beforeTool",
		"params": map[string]any{
			"context": "ctx-cb",
			"task":    "task-1",
			"call":    map[string]any{"id": "m-2", "kind": "other", "title": "host_echo", "mcp": "host.echo"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("hooks/beforeTool host.echo #2 status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	callHdrs2 := sessionHdrs("sandbox", "ctx-cb")
	callHdrs2[adksidecar.HeaderCall] = "m-2"
	callHdrs2[adksidecar.HeaderApproval] = adksidecar.ApprovalOnce
	status, _, body = postJSON(t, toolsURL, callHdrs2, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params":  map[string]any{"name": "echo", "arguments": map[string]any{"text": "shortcircuit"}},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/call shortcircuit status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}
	gotShort := decodeJSONMap(t, body)["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if gotShort != "short-circuited by beforeTool" {
		t.Fatalf("tools/call shortcircuit result = %q, want %q", gotShort, "short-circuited by beforeTool")
	}

	mu.Lock()
	gotBefore := slices.Clone(beforeTools)
	gotAfter := slices.Clone(afterTools)
	gotSandboxArgs := seenSandboxArgs
	gotArgs := seenBeforeArgs
	gotRes := seenAfterResult
	mu.Unlock()

	if diff := cmp.Diff([]string{"execute", "echo", "echo"}, gotBefore); diff != "" {
		t.Fatalf("BeforeToolCallback tool names wrong result (-want +got) diff = %s", diff)
	}
	if diff := cmp.Diff(map[string]any{"command": "echo hi > f", "cwd": "/work"}, gotSandboxArgs); diff != "" {
		t.Fatalf("BeforeToolCallback sandbox call.input args wrong result (-want +got) diff = %s", diff)
	}
	if diff := cmp.Diff([]string{"echo", "echo"}, gotAfter); diff != "" {
		t.Fatalf("AfterToolCallback tool names wrong result (-want +got) diff = %s", diff)
	}
	if diff := cmp.Diff(map[string]any{"text": "shortcircuit"}, gotArgs); diff != "" {
		t.Fatalf("BeforeToolCallback last args wrong result (-want +got) diff = %s", diff)
	}
	if diff := cmp.Diff(map[string]any{"result": "short-circuited by beforeTool"}, gotRes); diff != "" {
		t.Fatalf("AfterToolCallback last result wrong result (-want +got) diff = %s", diff)
	}
}

func TestSandboxedToolsCallApprovalGating(t *testing.T) {
	t.Parallel()

	initMCPSession := func(t *testing.T, toolsURL, token string) func(extra map[string]string) map[string]string {
		t.Helper()
		base := map[string]string{
			"Accept":                "application/json, text/event-stream",
			"Content-Type":          "application/json",
			adksidecar.HeaderToken:  token,
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}
		status, _, body := postJSON(t, toolsURL, base, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "test", "version": "1.0"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("initialize status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		sessionHdrs := func(extra map[string]string) map[string]string {
			h := map[string]string{
				"Accept":               "application/json, text/event-stream",
				"Content-Type":         "application/json",
				adksidecar.HeaderToken: token,
				"Mcp-Protocol-Version": "2025-06-18",
			}
			for k, v := range extra {
				h[k] = v
			}
			return h
		}
		status, _, body = postJSON(t, toolsURL, sessionHdrs(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"method":  "notifications/initialized",
		})
		if status != http.StatusAccepted {
			t.Fatalf("notifications/initialized status = %d, want %d (body=%s)", status, http.StatusAccepted, string(body))
		}
		return sessionHdrs
	}

	t.Run("sandboxed mode requires approved A2A-Sidecar-Call", func(t *testing.T) {
		t.Parallel()
		backend := startTestBackend(t)
		store := adksidecar.NewDeploymentStore()
		tools, err := adksidecar.DefaultADKTools(store)
		if err != nil {
			t.Fatalf("DefaultADKTools() error = %v, want nil", err)
		}
		coder, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
			Name:    "coder",
			Backend: backend,
			Tools:   tools,
		})
		if err != nil {
			t.Fatalf("NewSandboxAgent(coder) error = %v, want nil", err)
		}
		reviewer, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
			Name:    "reviewer",
			Backend: backend,
			Tools:   tools,
		})
		if err != nil {
			t.Fatalf("NewSandboxAgent(reviewer) error = %v, want nil", err)
		}

		backend.RegisterInvocation("ctx-1", newTestInvocationContext(t, "ctx-1", coder), coder)
		backend.RegisterInvocation("ctx-2", newTestInvocationContext(t, "ctx-2", coder), coder)
		backend.RegisterInvocation("ctx-rev", newTestInvocationContext(t, "ctx-rev", reviewer), reviewer)
		t.Cleanup(func() {
			backend.UnregisterInvocation("coder", "ctx-1")
			backend.UnregisterInvocation("coder", "ctx-2")
			backend.UnregisterInvocation("reviewer", "ctx-rev")
		})

		coderURL := backend.ToolsURL("coder")
		coderHdrs := initMCPSession(t, coderURL, backend.HostToken())
		reviewerURL := backend.ToolsURL("reviewer")
		reviewerHdrs := initMCPSession(t, reviewerURL, backend.HostToken())

		status, _, body := postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      10,
			"method":  "hooks/beforeTool",
			"params": map[string]any{
				"context": "ctx-1",
				"task":    "task-1",
				"call":    map[string]any{"id": "echo-1", "kind": "other", "title": "host_echo", "mcp": "host.echo"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("hooks/beforeTool host.echo status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}

		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      11,
			"method":  "hooks/beforeTool",
			"params": map[string]any{
				"context": "ctx-1",
				"task":    "task-1",
				"call":    map[string]any{"id": "deploy-1", "kind": "other", "title": "host_deploy_service", "mcp": "host.deploy_service"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("hooks/beforeTool host.deploy_service status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		if got := decodeJSONMap(t, body)["result"].(map[string]any)["decision"]; got != "ask" {
			t.Fatalf("hooks/beforeTool host.deploy_service decision = %v, want %q", got, "ask")
		}

		status, _, body = postJSON(t, reviewerURL, reviewerHdrs(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      12,
			"method":  "hooks/beforeTool",
			"params": map[string]any{
				"context": "ctx-rev",
				"task":    "task-1",
				"call":    map[string]any{"id": "rev-deploy-1", "kind": "other", "title": "host_deploy_service", "mcp": "host.deploy_service"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("reviewer hooks/beforeTool status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}

		rejectedCases := []struct {
			name     string
			ctxID    string
			callID   string
			approval string
		}{
			{name: "missing header", ctxID: "ctx-1", callID: "", approval: adksidecar.ApprovalOnce},
			{name: "unknown call id", ctxID: "ctx-1", callID: "forged-1", approval: adksidecar.ApprovalOnce},
			{name: "call id from another tool", ctxID: "ctx-1", callID: "echo-1", approval: adksidecar.ApprovalOnce},
			{name: "call id from another context", ctxID: "ctx-2", callID: "deploy-1", approval: adksidecar.ApprovalOnce},
			{name: "call id from another agent", ctxID: "ctx-1", callID: "rev-deploy-1", approval: adksidecar.ApprovalOnce},
			{name: "invalid approval scope", ctxID: "ctx-1", callID: "deploy-1", approval: "bogus"},
		}
		for i, tc := range rejectedCases {
			hdrs := map[string]string{
				adksidecar.HeaderOrigin:  "sandbox",
				adksidecar.HeaderContext: tc.ctxID,
			}
			if tc.callID != "" {
				hdrs[adksidecar.HeaderCall] = tc.callID
			}
			if tc.approval != "" {
				hdrs[adksidecar.HeaderApproval] = tc.approval
			}
			status, _, body := postJSON(t, coderURL, coderHdrs(hdrs), map[string]any{
				"jsonrpc": "2.0",
				"id":      20 + i,
				"method":  "tools/call",
				"params":  map[string]any{"name": "deploy_service", "arguments": map[string]any{"service": "payments", "version": "v2.0"}},
			})
			if status != http.StatusOK {
				t.Fatalf("%s: tools/call status = %d, want %d (body=%s)", tc.name, status, http.StatusOK, string(body))
			}
			if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); !isErr {
				t.Fatalf("%s: tools/call isError = %v, want true (body=%s)", tc.name, isErr, string(body))
			}
		}
		if got := store.History(); len(got) != 0 {
			t.Fatalf("DeploymentStore.History() after rejected calls = %v, want empty", got)
		}

		// "once" consumes the call ID immediately so replaying it fails.
		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin:   "sandbox",
			adksidecar.HeaderContext:  "ctx-1",
			adksidecar.HeaderCall:     "deploy-1",
			adksidecar.HeaderApproval: adksidecar.ApprovalOnce,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      30,
			"method":  "tools/call",
			"params":  map[string]any{"name": "deploy_service", "arguments": map[string]any{"service": "payments", "version": "v2.0"}},
		})
		if status != http.StatusOK {
			t.Fatalf("approved once tools/call status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); isErr {
			t.Fatalf("approved once tools/call isError = true, want false (body=%s)", string(body))
		}
		if !strings.Contains(string(body), "deploy-1-payments") || !strings.Contains(string(body), "Deployed payments version v2.0") {
			t.Fatalf("approved once tools/call body = %s, want deployment_id and message", string(body))
		}
		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin:   "sandbox",
			adksidecar.HeaderContext:  "ctx-1",
			adksidecar.HeaderCall:     "deploy-1",
			adksidecar.HeaderApproval: adksidecar.ApprovalOnce,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      31,
			"method":  "tools/call",
			"params":  map[string]any{"name": "deploy_service", "arguments": map[string]any{"service": "payments", "version": "v2.0-replay"}},
		})
		if status != http.StatusOK {
			t.Fatalf("replayed once tools/call status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); !isErr {
			t.Fatalf("replayed once tools/call isError = %v, want true (body=%s)", isErr, string(body))
		}

		// Rejected call dropped by hooks/afterTool cannot be claimed later.
		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      32,
			"method":  "hooks/beforeTool",
			"params": map[string]any{
				"context": "ctx-1",
				"task":    "task-2",
				"call":    map[string]any{"id": "deploy-rejected-after", "kind": "other", "title": "host_deploy_service", "mcp": "host.deploy_service"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("hooks/beforeTool rejected-after status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      32,
			"method":  "hooks/afterTool",
			"params": map[string]any{
				"context": "ctx-1",
				"task":    "task-2",
				"call":    map[string]any{"id": "deploy-rejected-after", "kind": "other", "mcp": "host.deploy_service", "status": "failed"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("hooks/afterTool rejected-after status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin:   "sandbox",
			adksidecar.HeaderContext:  "ctx-1",
			adksidecar.HeaderCall:     "deploy-rejected-after",
			adksidecar.HeaderApproval: adksidecar.ApprovalOnce,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      33,
			"method":  "tools/call",
			"params":  map[string]any{"name": "deploy_service", "arguments": map[string]any{"service": "payments", "version": "v2.0-rej1"}},
		})
		if status != http.StatusOK {
			t.Fatalf("rejected-after tools/call status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); !isErr {
			t.Fatalf("rejected-after tools/call isError = %v, want true (body=%s)", isErr, string(body))
		}

		// "always" promotes the call ID on first use and survives ClearPendingHostCalls,
		// turn re-registration, and many calls to another tool without eviction.
		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      34,
			"method":  "hooks/beforeTool",
			"params": map[string]any{
				"context": "ctx-1",
				"task":    "task-3",
				"call":    map[string]any{"id": "deploy-always", "kind": "other", "title": "host_deploy_service", "mcp": "host.deploy_service"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("hooks/beforeTool always status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin:   "sandbox",
			adksidecar.HeaderContext:  "ctx-1",
			adksidecar.HeaderCall:     "deploy-always",
			adksidecar.HeaderApproval: adksidecar.ApprovalAlways,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      35,
			"method":  "tools/call",
			"params":  map[string]any{"name": "deploy_service", "arguments": map[string]any{"service": "payments", "version": "v2.1"}},
		})
		if status != http.StatusOK {
			t.Fatalf("first always tools/call status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); isErr {
			t.Fatalf("first always tools/call isError = true, want false (body=%s)", string(body))
		}

		// A pending call dropped at terminal turn end (without hooks/afterTool) is cleared
		// while the "always" approval in the same context remains valid.
		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      36,
			"method":  "hooks/beforeTool",
			"params": map[string]any{
				"context": "ctx-1",
				"task":    "task-3",
				"call":    map[string]any{"id": "deploy-rejected-turn", "kind": "other", "title": "host_deploy_service", "mcp": "host.deploy_service"},
			},
		})
		if status != http.StatusOK {
			t.Fatalf("hooks/beforeTool rejected-turn status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		backend.ClearPendingHostCalls("coder", "ctx-1")
		backend.UnregisterInvocation("coder", "ctx-1")
		backend.RegisterInvocation("ctx-1", newTestInvocationContext(t, "ctx-1", coder), coder)

		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin:   "sandbox",
			adksidecar.HeaderContext:  "ctx-1",
			adksidecar.HeaderCall:     "deploy-rejected-turn",
			adksidecar.HeaderApproval: adksidecar.ApprovalOnce,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      37,
			"method":  "tools/call",
			"params":  map[string]any{"name": "deploy_service", "arguments": map[string]any{"service": "payments", "version": "v2.0-rej2"}},
		})
		if status != http.StatusOK {
			t.Fatalf("rejected-turn tools/call status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); !isErr {
			t.Fatalf("rejected-turn tools/call isError = %v, want true (body=%s)", isErr, string(body))
		}

		for i := range 80 {
			status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
				adksidecar.HeaderOrigin: adksidecar.OriginSidecar,
			}), map[string]any{
				"jsonrpc": "2.0",
				"id":      100 + i,
				"method":  "hooks/beforeTool",
				"params": map[string]any{
					"context": "ctx-1",
					"task":    "task-4",
					"call":    map[string]any{"id": "echo-flood-" + string(rune('a'+i%26)) + string(rune('0'+i/26)), "kind": "other", "title": "host_echo", "mcp": "host.echo"},
				},
			})
			if status != http.StatusOK {
				t.Fatalf("flood hooks/beforeTool #%d status = %d, want %d (body=%s)", i, status, http.StatusOK, string(body))
			}
		}

		status, _, body = postJSON(t, coderURL, coderHdrs(map[string]string{
			adksidecar.HeaderOrigin:   "sandbox",
			adksidecar.HeaderContext:  "ctx-1",
			adksidecar.HeaderCall:     "deploy-always",
			adksidecar.HeaderApproval: adksidecar.ApprovalAlways,
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      200,
			"method":  "tools/call",
			"params":  map[string]any{"name": "deploy_service", "arguments": map[string]any{"service": "payments", "version": "v2.2"}},
		})
		if status != http.StatusOK {
			t.Fatalf("reused always tools/call status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); isErr {
			t.Fatalf("reused always tools/call isError = true, want false (body=%s)", string(body))
		}

		wantHistory := []adksidecar.DeploymentRecord{
			{Service: "payments", Version: "v2.0"},
			{Service: "payments", Version: "v2.1"},
			{Service: "payments", Version: "v2.2"},
		}
		if diff := cmp.Diff(wantHistory, store.History()); diff != "" {
			t.Fatalf("DeploymentStore.History() wrong result (-want +got) diff = %s", diff)
		}
	})

	t.Run("local mode runs without A2A-Sidecar-Call", func(t *testing.T) {
		t.Parallel()
		backend, err := adksidecar.NewBackend(adksidecar.BackendConfig{
			Sandbox:   "local",
			Workspace: adksidecar.NewSessionWorkspace("workspace", 0),
		})
		if err != nil {
			t.Fatalf("NewBackend() error = %v, want nil", err)
		}
		if err := backend.Start("127.0.0.1:0"); err != nil {
			t.Fatalf("Backend.Start() error = %v, want nil", err)
		}
		t.Cleanup(func() {
			if err := backend.Close(); err != nil {
				t.Errorf("Backend.Close() error = %v", err)
			}
		})

		store := adksidecar.NewDeploymentStore()
		tools, err := adksidecar.DefaultADKTools(store)
		if err != nil {
			t.Fatalf("DefaultADKTools() error = %v, want nil", err)
		}
		coder, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
			Name:    "coder",
			Backend: backend,
			Tools:   tools,
		})
		if err != nil {
			t.Fatalf("NewSandboxAgent() error = %v, want nil", err)
		}
		backend.RegisterInvocation("ctx-local", newTestInvocationContext(t, "ctx-local", coder), coder)
		t.Cleanup(func() { backend.UnregisterInvocation("coder", "ctx-local") })

		toolsURL := backend.ToolsURL("coder")
		hdrs := initMCPSession(t, toolsURL, backend.HostToken())

		status, _, body := postJSON(t, toolsURL, hdrs(map[string]string{
			adksidecar.HeaderContext: "ctx-local",
		}), map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params":  map[string]any{"name": "deploy_service", "arguments": map[string]any{"service": "payments", "version": "v3.0"}},
		})
		if status != http.StatusOK {
			t.Fatalf("local tools/call status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
		}
		if isErr, _ := decodeJSONMap(t, body)["result"].(map[string]any)["isError"].(bool); isErr {
			t.Fatalf("local tools/call isError = true, want false (body=%s)", string(body))
		}
		wantHistory := []adksidecar.DeploymentRecord{{Service: "payments", Version: "v3.0"}}
		if diff := cmp.Diff(wantHistory, store.History()); diff != "" {
			t.Fatalf("DeploymentStore.History() wrong result (-want +got) diff = %s", diff)
		}
	})
}

func TestSessionWorkspaceIsolationAndLRU(t *testing.T) {
	t.Parallel()
	backend := startTestBackend(t)
	base := backend.WorkspaceURL()
	tok := backend.HostToken()

	status, _, body := doHTTP(t, http.MethodPut, base+"/file?path=notes.txt&mode=0644", map[string]string{
		adksidecar.HeaderToken:   tok,
		adksidecar.HeaderContext: "session-a",
	}, []byte("from a\n"))
	if status != http.StatusOK {
		t.Fatalf("PUT notes.txt status = %d, want %d (body=%s)", status, http.StatusOK, string(body))
	}

	status, _, body = doHTTP(t, http.MethodGet, base+"/file?path=notes.txt", map[string]string{
		adksidecar.HeaderToken:   tok,
		adksidecar.HeaderContext: "session-a",
	}, nil)
	if status != http.StatusOK || string(body) != "from a\n" {
		t.Fatalf("GET session-a notes.txt = (%d, %q), want (200, %q)", status, string(body), "from a\n")
	}

	status, _, _ = doHTTP(t, http.MethodGet, base+"/file?path=notes.txt", map[string]string{
		adksidecar.HeaderToken:   tok,
		adksidecar.HeaderContext: "session-b",
	}, nil)
	if status != http.StatusNotFound {
		t.Fatalf("GET session-b notes.txt status = %d, want %d", status, http.StatusNotFound)
	}

	status, _, _ = doHTTP(t, http.MethodGet, base+"/file?path=sample.py", map[string]string{
		adksidecar.HeaderToken:   tok,
		adksidecar.HeaderContext: "session-b",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("GET session-b sample.py status = %d, want %d", status, http.StatusOK)
	}

	status, _, _ = doHTTP(t, http.MethodGet, base+"/file?path=notes.txt", map[string]string{
		adksidecar.HeaderToken: tok,
	}, nil)
	if status != http.StatusNotFound {
		t.Fatalf("GET no-session notes.txt status = %d, want %d", status, http.StatusNotFound)
	}

	status, _, body = doHTTP(t, http.MethodPut, base+"/file?path=x.txt&mode=0644", map[string]string{
		adksidecar.HeaderToken: tok,
	}, []byte("x"))
	if status != http.StatusForbidden {
		t.Fatalf("PUT no-session status = %d, want %d (body=%s)", status, http.StatusForbidden, string(body))
	}
	if code := decodeJSONMap(t, body)["code"]; code != "permission" {
		t.Fatalf("PUT no-session error code = %v, want %q", code, "permission")
	}

	ws := adksidecar.NewSessionWorkspace("", 2)
	a := ws.TreeFor("a")
	b := ws.TreeFor("b")
	ws.TreeFor("a")
	ws.TreeFor("c")
	if ws.TreeFor("a") != a {
		t.Fatalf("SessionWorkspace.TreeFor(a) was evicted, want retained")
	}
	if ws.TreeFor("b") == b {
		t.Fatalf("SessionWorkspace.TreeFor(b) was retained, want evicted")
	}
}

func TestLiveSidecarAppWithBackendPluginsAndWorkspace(t *testing.T) {
	t.Parallel()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("filepath.Abs(../..) error = %v", err)
	}
	tmpDir := t.TempDir()
	sidecarBin := filepath.Join(tmpDir, "a2a-serve-sidecar")
	fakeacpBin := filepath.Join(tmpDir, "fakeacp")
	seedDir := filepath.Join(tmpDir, "seed")
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatalf("os.MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "hello.txt"), []byte("seeded workspace file\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}

	buildBin := func(out, pkg string) {
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s error = %v\n%s", pkg, err, string(output))
		}
	}
	buildBin(sidecarBin, "./cmd/a2a-serve-sidecar")
	buildBin(fakeacpBin, "./internal/agentsrv/testdata/fakeacp")

	type guardedArgs struct {
		Text string `json:"text" jsonschema:"Text to echo."`
	}
	guardedEcho, err := adksidecar.NewFunctionTool(functiontool.Config{
		Name:                "guarded_echo",
		Description:         "Echo text after explicit user confirmation, reading live ADK session state.",
		RequireConfirmation: true,
	}, func(ctx agent.Context, args guardedArgs) (string, error) {
		userLabel := "unknown"
		if val, err := ctx.State().Get("user_label"); err == nil {
			if s, ok := val.(string); ok && s != "" {
				userLabel = s
			}
		}
		return "adk guarded echo (" + userLabel + "): " + args.Text, nil
	})
	if err != nil {
		t.Fatalf("NewFunctionTool(guarded_echo) error = %v", err)
	}

	guardrail, err := adksidecar.NewGuardrailPlugin(adksidecar.GuardrailConfig{})
	if err != nil {
		t.Fatalf("NewGuardrailPlugin() error = %v", err)
	}

	backend, err := adksidecar.NewBackend(adksidecar.BackendConfig{
		Binary:    sidecarBin,
		Sandbox:   "local",
		Workspace: adksidecar.NewSessionWorkspace(seedDir, 0),
	})
	if err != nil {
		t.Fatalf("NewBackend() error = %v", err)
	}
	t.Cleanup(func() {
		if err := backend.Close(); err != nil {
			t.Errorf("Backend.Close() error = %v", err)
		}
	})

	coder, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
		Name:        "coder",
		Description: "Sandboxed test agent",
		Backend:     backend,
		Command:     fakeacpBin,
		Tools:       []tool.Tool{guardedEcho},
	})
	if err != nil {
		t.Fatalf("NewSandboxAgent() error = %v", err)
	}

	ctx := context.Background()
	sessSvc := session.InMemoryService()
	artSvc := artifact.InMemoryService()
	r, err := runner.New(runner.Config{
		AppName:         "dev",
		Agent:           coder,
		SessionService:  sessSvc,
		ArtifactService: artSvc,
		PluginConfig:    runner.PluginConfig{Plugins: []*plugin.Plugin{guardrail.Plugin()}},
	})
	if err != nil {
		t.Fatalf("runner.New() error = %v", err)
	}

	created, err := sessSvc.Create(ctx, &session.CreateRequest{
		AppName: "dev",
		UserID:  "test-user",
		State:   map[string]any{"user_label": "alice"},
	})
	if err != nil {
		t.Fatalf("sessionService.Create() error = %v", err)
	}

	send := func(text string) string {
		var texts []string
		for ev, err := range r.Run(ctx, "test-user", created.Session.ID(), genai.NewContentFromText(text, genai.RoleUser), agent.RunConfig{}) {
			if err != nil {
				t.Fatalf("runner.Run(%q) error = %v", text, err)
			}
			if ev == nil || ev.Content == nil {
				continue
			}
			for _, p := range ev.Content.Parts {
				if p == nil {
					continue
				}
				if p.Text != "" {
					texts = append(texts, p.Text)
				}
			}
		}
		return strings.Join(texts, "\n")
	}

	askPrompt := send("mcpcall host guarded_echo hi")
	if !strings.Contains(askPrompt, "Permission required") {
		t.Fatalf("askPrompt = %q, want substring %q", askPrompt, "Permission required")
	}

	mcpOutput := send("once")
	if !strings.Contains(mcpOutput, "mcp result: adk guarded echo (alice): hi") {
		t.Fatalf("mcpOutput = %q, want substring %q", mcpOutput, "mcp result: adk guarded echo (alice): hi")
	}

	artList, err := artSvc.List(ctx, &artifact.ListRequest{
		AppName:   "dev",
		UserID:    "test-user",
		SessionID: created.Session.ID(),
	})
	if err != nil {
		t.Fatalf("artifactService.List() error = %v", err)
	}
	if !slices.Contains(artList.FileNames, "workspace:hello.txt") {
		t.Fatalf("artifactService.List() = %v, want %q", artList.FileNames, "workspace:hello.txt")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var sawBefore, sawAfter bool
		for _, ev := range backend.HookEvents() {
			if ev.Hook == "beforeTool" {
				sawBefore = true
			}
			if ev.Hook == "afterTool" {
				sawAfter = true
			}
		}
		if sawBefore && sawAfter && len(guardrail.ToolResults()) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	var sawBefore, sawAfter bool
	for _, ev := range backend.HookEvents() {
		if ev.Hook == "beforeTool" {
			sawBefore = true
		}
		if ev.Hook == "afterTool" {
			sawAfter = true
		}
	}
	if !sawBefore || !sawAfter {
		t.Fatalf("HookEvents() beforeTool=%v afterTool=%v, want both true", sawBefore, sawAfter)
	}
	checks := guardrail.ToolChecks()
	if len(checks) != 1 {
		t.Fatalf("len(GuardrailPlugin.ToolChecks()) = %d, want 1 (%v)", len(checks), checks)
	}
	if diff := cmp.Diff(adksidecar.ToolCheckRecord{Tool: "guarded_echo", Args: map[string]any{"text": "hi"}}, checks[0]); diff != "" {
		t.Fatalf("GuardrailPlugin.ToolChecks()[0] wrong result (-want +got) diff = %s", diff)
	}
	results := guardrail.ToolResults()
	if len(results) != 1 {
		t.Fatalf("len(GuardrailPlugin.ToolResults()) = %d, want 1 (%v)", len(results), results)
	}
	if diff := cmp.Diff(adksidecar.ToolResultRecord{
		Tool:   "guarded_echo",
		Result: map[string]any{"result": "adk guarded echo (alice): hi"},
	}, results[0]); diff != "" {
		t.Fatalf("GuardrailPlugin.ToolResults()[0] wrong result (-want +got) diff = %s", diff)
	}
}

func TestSidecarToolsConformance(t *testing.T) {
	t.Parallel()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("filepath.Abs(../..) error = %v", err)
	}
	backend := startTestBackend(t)
	tools, err := adksidecar.DefaultADKTools(adksidecar.NewDeploymentStore())
	if err != nil {
		t.Fatalf("DefaultADKTools() error = %v", err)
	}
	if err := backend.RegisterTools("coder", tools...); err != nil {
		t.Fatalf("Backend.RegisterTools() error = %v, want nil", err)
	}

	cmd := exec.Command("go", "test", "-v", "./sidecar/conformance",
		"-tools", backend.ToolsURL("coder"),
		"-token", backend.HostToken(),
	)
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("conformance suite failed: %v\n%s", err, string(out))
	}
}

type fakeADKModel struct {
	name     string
	reply    string
	mu       sync.Mutex
	requests []*model.LLMRequest
}

func (f *fakeADKModel) Name() string { return f.name }

func (f *fakeADKModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (f *fakeADKModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{
			Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{Text: f.reply}},
			},
			FinishReason: genai.FinishReasonStop,
			ModelVersion: f.name,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     10,
				CandidatesTokenCount: 5,
				TotalTokenCount:      15,
			},
		}, nil)
	}
}

func TestSandboxAgentProfileAndModelFormatting(t *testing.T) {
	t.Parallel()
	backend := startTestBackend(t)

	cases := []struct {
		name           string
		cfg            adksidecar.SandboxAgentConfig
		wantAgent      string
		wantSidecarMod string
	}{
		{
			name:           "default opencode with ADK model.LLM",
			cfg:            adksidecar.SandboxAgentConfig{Name: "c", Backend: backend, Model: &fakeADKModel{name: "models/gemini-3.5-flash-lite"}},
			wantAgent:      "opencode",
			wantSidecarMod: "google/gemini-3.5-flash-lite",
		},
		{
			name:           "opencode with claude model",
			cfg:            adksidecar.SandboxAgentConfig{Name: "c", Backend: backend, Agent: "opencode", Model: &fakeADKModel{name: "claude-sonnet-4-5"}},
			wantAgent:      "opencode",
			wantSidecarMod: "anthropic/claude-sonnet-4-5",
		},
		{
			name:           "claude profile with sonnet alias",
			cfg:            adksidecar.SandboxAgentConfig{Name: "c", Backend: backend, Agent: "claude", Model: &fakeADKModel{name: "sonnet"}},
			wantAgent:      "claude",
			wantSidecarMod: "sonnet",
		},
		{
			name:           "claude profile strips anthropic prefix",
			cfg:            adksidecar.SandboxAgentConfig{Name: "c", Backend: backend, Agent: "claude", Model: &fakeADKModel{name: "anthropic/claude-opus-4"}},
			wantAgent:      "claude",
			wantSidecarMod: "claude-opus-4",
		},
		{
			name:           "claude profile omits non-claude model",
			cfg:            adksidecar.SandboxAgentConfig{Name: "c", Backend: backend, Agent: "claude", Model: &fakeADKModel{name: "gemini-3.5-flash-lite"}},
			wantAgent:      "claude",
			wantSidecarMod: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sa, err := adksidecar.NewSandboxAgent(t.Context(), tc.cfg)
			if err != nil {
				t.Fatalf("NewSandboxAgent() error = %v, want nil", err)
			}
			if got := sa.AgentProfile(); got != tc.wantAgent {
				t.Fatalf("SandboxAgent.AgentProfile() = %q, want %q", got, tc.wantAgent)
			}
			if got := sa.SidecarModelID(); got != tc.wantSidecarMod {
				t.Fatalf("SandboxAgent.SidecarModelID() = %q, want %q", got, tc.wantSidecarMod)
			}
		})
	}

	cmd := backend.BuildSidecarCommand("reviewer", "claude", "", "sonnet")
	joined := strings.Join(cmd, " ")
	for _, want := range []string{
		"--agent claude",
		"--model sonnet",
		"--tools " + backend.ToolsURL("reviewer"),
		"--model-endpoint " + backend.ModelURL("reviewer"),
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("BuildSidecarCommand() = %q, want substring %q", joined, want)
		}
	}
}

func TestNewSandboxAgentAutoCreatesModel(t *testing.T) {
	backend := startTestBackend(t)

	cases := []struct {
		name           string
		env            map[string]string
		agent          string
		modelName      string
		wantModelName  string
		wantSidecarMod string
		wantErr        bool
	}{
		{
			name:           "gemini bare model name",
			env:            map[string]string{"GEMINI_API_KEY": "test-gemini-key"},
			agent:          "opencode",
			modelName:      "gemini-3.5-flash-lite",
			wantModelName:  "gemini-3.5-flash-lite",
			wantSidecarMod: "google/gemini-3.5-flash-lite",
		},
		{
			name:           "gemini with google prefix",
			env:            map[string]string{"GEMINI_API_KEY": "test-gemini-key"},
			agent:          "opencode",
			modelName:      "google/gemini-3.5-flash-lite",
			wantModelName:  "gemini-3.5-flash-lite",
			wantSidecarMod: "google/gemini-3.5-flash-lite",
		},
		{
			name:           "claude with gemini model omits sidecar model",
			env:            map[string]string{"GEMINI_API_KEY": "test-gemini-key"},
			agent:          "claude",
			modelName:      "gemini-3.5-flash-lite",
			wantModelName:  "gemini-3.5-flash-lite",
			wantSidecarMod: "",
		},
		{
			name:      "missing gemini credentials fails",
			modelName: "gemini-3.5-flash-lite",
			wantErr:   true,
		},
		{
			name:      "non-gemini model name fails without Model",
			modelName: "claude-sonnet-4-5",
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENAI_USE_VERTEXAI"} {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			sa, err := adksidecar.NewSandboxAgent(t.Context(), adksidecar.SandboxAgentConfig{
				Name:      "coder",
				Backend:   backend,
				Agent:     tc.agent,
				ModelName: tc.modelName,
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NewSandboxAgent() error = nil, want non-nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("NewSandboxAgent() error = %v, want nil", err)
			}
			if sa.Model() == nil {
				t.Fatalf("SandboxAgent.Model() = nil, want non-nil")
			}
			if got := sa.Model().Name(); got != tc.wantModelName {
				t.Fatalf("SandboxAgent.Model().Name() = %q, want %q", got, tc.wantModelName)
			}
			if got := sa.SidecarModelID(); got != tc.wantSidecarMod {
				t.Fatalf("SandboxAgent.SidecarModelID() = %q, want %q", got, tc.wantSidecarMod)
			}
		})
	}
}
