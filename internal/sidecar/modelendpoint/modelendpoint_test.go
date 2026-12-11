// Copyright 2026 The A2A Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package modelendpoint_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/core/egress"
	"github.com/a2aproject/a2a-serve/internal/sidecar/modelendpoint"
	"github.com/a2aproject/a2a-serve/internal/testutil"
)

func TestParseURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		wantNet string
		wantPth string
		wantErr string
	}{
		{name: "http root", raw: "http://127.0.0.1:9000", wantNet: "tcp", wantPth: "/"},
		{name: "http path", raw: "http://127.0.0.1:9000/model", wantNet: "tcp", wantPth: "/model"},
		{name: "unix socket", raw: "unix:///run/host/model.sock", wantNet: "unix", wantPth: "/"},
		{name: "relative unix", raw: "unix://model.sock", wantErr: "not absolute"},
		{name: "https unsupported", raw: "https://127.0.0.1:9000/model", wantErr: "isn't http or unix"},
		{name: "missing port", raw: "http://127.0.0.1/model", wantErr: "has no port"},
		{name: "userinfo rejected", raw: "http://u:secret@127.0.0.1:9000/model", wantErr: "can't carry credentials"},
		{name: "query rejected", raw: "http://127.0.0.1:9000/model?k=v", wantErr: "can't have a query or fragment"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			netw, _, pth, err := modelendpoint.ParseURL(tc.raw)
			if tc.wantErr != "" {
				if err == nil || (!strings.Contains(err.Error(), tc.wantErr) && !strings.Contains(err.Error(), "isn't absolute")) {
					t.Fatalf("ParseURL(%q) error = %v, want substring %q", tc.raw, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseURL(%q) error = %v, want nil", tc.raw, err)
			}
			if netw != tc.wantNet || pth != tc.wantPth {
				t.Fatalf("ParseURL(%q) = (%q, %q), want (%q, %q)", tc.raw, netw, pth, tc.wantNet, tc.wantPth)
			}
		})
	}
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func newBoundaryClient(t *testing.T, router egress.Router, key string) *http.Client {
	t.Helper()
	b, err := egress.New(egress.Config{Router: router, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("egress.New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Errorf("Boundary.Close() error = %v", err)
		}
	})
	ep, err := b.Open("test", key)
	if err != nil {
		t.Fatalf("Boundary.Open() error = %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- ep.Serve(ln) }()
	t.Cleanup(func() {
		if err := ep.Close(); err != nil {
			t.Errorf("Endpoint.Close() error = %v", err)
		}
		if err := <-done; !errors.Is(err, net.ErrClosed) {
			t.Errorf("Endpoint.Serve() error = %v, want %v", err, net.ErrClosed)
		}
	})
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ep.CA()) {
		t.Fatal("CertPool.AppendCertsFromPEM() = false")
	}
	addr := ln.Addr().String()
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DisableCompression: true,
			DialContext: func(ctx context.Context, _, target string) (net.Conn, error) {
				var d net.Dialer
				c, err := d.DialContext(ctx, "tcp", addr)
				if err != nil {
					return nil, err
				}
				if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
					return nil, errors.Join(err, c.Close())
				}
				br := bufio.NewReader(c)
				resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
				if err != nil {
					return nil, errors.Join(err, c.Close())
				}
				if resp.StatusCode != http.StatusOK {
					return nil, errors.Join(fmt.Errorf("CONNECT %s status = %d", target, resp.StatusCode), c.Close())
				}
				return &bufferedConn{Conn: c, r: br}, nil
			},
			TLSClientConfig: &tls.Config{RootCAs: roots},
		},
	}
}

func doRoutedRequest(t *testing.T, client *http.Client, req *http.Request) *http.Response {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do(%s %s) error = %v, want nil", req.Method, req.URL, err)
	}
	return resp
}

func TestRouterGeminiTranslation(t *testing.T) {
	t.Parallel()
	const hostToken = "gemini-host-token"

	var (
		mu      sync.Mutex
		gotReq  modelendpoint.Request
		gotHdrs http.Header
	)
	chunk1Sent := make(chan struct{})
	releaseChunk2 := make(chan struct{})

	hostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var parsed modelendpoint.Request
		if err := json.Unmarshal(body, &parsed); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotReq = parsed
		gotHdrs = r.Header.Clone()
		mu.Unlock()

		switch parsed.Model {
		case "gemini-error":
			http.Error(w, "quota exceeded", http.StatusTooManyRequests)
		case "gemini-shortcircuit":
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"blocked"}]},"finishReason":"STOP"}]}`); err != nil {
				t.Errorf("writing shortcircuit response error = %v", err)
			}
		case "gemini-stream-sse":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			if _, err := io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"chunk-1\"}]}}]}\n\n"); err != nil {
				t.Errorf("writing SSE chunk 1 error = %v", err)
			}
			flusher.Flush()
			close(chunk1Sent)
			<-releaseChunk2
			if _, err := io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"chunk-2\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":4,\"totalTokenCount\":7}}\n\n"); err != nil {
				t.Errorf("writing SSE chunk 2 error = %v", err)
			}
			flusher.Flush()
		case "gemini-stream-array":
			w.Header().Set("Content-Type", "text/event-stream")
			if _, err := io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"a\"}]}}]}\n\ndata: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"b\"}]},\"finishReason\":\"STOP\"}]}\n\n"); err != nil {
				t.Errorf("writing SSE array chunks error = %v", err)
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello gemini"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7},"modelVersion":"gemini-2.5-flash"}`); err != nil {
				t.Errorf("writing JSON response error = %v", err)
			}
		}
	}))
	t.Cleanup(hostSrv.Close)

	router, err := modelendpoint.NewRouter(modelendpoint.Config{
		URL:   hostSrv.URL + "/model",
		Token: hostToken,
		Task:  func(key string) string { return "task-" + key },
	})
	if err != nil {
		t.Fatalf("NewRouter() error = %v, want nil", err)
	}
	t.Cleanup(router.CloseIdleConnections)

	const geminiHost = "generativelanguage.googleapis.com"
	client := newBoundaryClient(t, router, "ctx-1")

	// Non-streaming generateContent + header sanitization.
	reqBody := `{
		"contents":[{"role":"user","parts":[{"text":"hi"}]}],
		"systemInstruction":{"parts":[{"text":"be concise"}]},
		"tools":[{"functionDeclarations":[{"name":"echo","parametersJsonSchema":{"type":"object"}}]}],
		"generationConfig":{"temperature":0.25,"maxOutputTokens":128}
	}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+geminiHost+"/v1beta/models/gemini-2.5-flash:generateContent?key=placeholder", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("http.NewRequest() error = %v", err)
	}
	req.Header.Set("A2A-Sidecar-Context", "spoofed")
	req.Header.Set("X-Goog-Api-Key", "placeholder")
	resp := doRoutedRequest(t, client, req)
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll() error = %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("resp.Body.Close() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("generateContent status = %d, want 200 (body=%s)", resp.StatusCode, string(respBody))
	}
	if !strings.Contains(string(respBody), `"hello gemini"`) {
		t.Fatalf("generateContent body = %s, want hello gemini", string(respBody))
	}

	mu.Lock()
	snapReq := gotReq
	snapHdrs := gotHdrs
	mu.Unlock()
	if snapReq.Model != "gemini-2.5-flash" || snapReq.Stream {
		t.Fatalf("canonical Request model/stream = (%q, %v), want (%q, false)", snapReq.Model, snapReq.Stream, "gemini-2.5-flash")
	}
	var gotCfg map[string]any
	if err := json.Unmarshal(snapReq.Config, &gotCfg); err != nil {
		t.Fatalf("json.Unmarshal(config) error = %v", err)
	}
	if gotCfg["temperature"] != 0.25 || gotCfg["maxOutputTokens"] != float64(128) || gotCfg["systemInstruction"] == nil || gotCfg["tools"] == nil {
		t.Fatalf("canonical Request.Config = %v, want merged generationConfig + systemInstruction + tools", gotCfg)
	}
	if snapHdrs.Get(modelendpoint.HeaderContext) != "ctx-1" || snapHdrs.Get(modelendpoint.HeaderTask) != "task-ctx-1" || snapHdrs.Get(modelendpoint.HeaderToken) != hostToken || snapHdrs.Get(modelendpoint.HeaderProvider) != modelendpoint.ProviderGemini {
		t.Fatalf("host headers = ctx:%q task:%q token:%q provider:%q", snapHdrs.Get(modelendpoint.HeaderContext), snapHdrs.Get(modelendpoint.HeaderTask), snapHdrs.Get(modelendpoint.HeaderToken), snapHdrs.Get(modelendpoint.HeaderProvider))
	}
	if snapHdrs.Get("X-Goog-Api-Key") != "" {
		t.Fatalf("host got leaked X-Goog-Api-Key = %q, want empty", snapHdrs.Get("X-Goog-Api-Key"))
	}

	// Incremental SSE streaming: chunk 1 arrives before chunk 2 is released.
	sseReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+geminiHost+"/v1beta/models/gemini-stream-sse:streamGenerateContent?alt=sse", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"stream"}]}]}`))
	if err != nil {
		t.Fatalf("http.NewRequest(sse) error = %v", err)
	}
	sseResp := doRoutedRequest(t, client, sseReq)
	defer func() {
		if err := sseResp.Body.Close(); err != nil {
			t.Errorf("sseResp.Body.Close() error = %v", err)
		}
	}()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE response = %d %q, want 200 text/event-stream", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}
	<-chunk1Sent
	br := bufio.NewReader(sseResp.Body)
	firstLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("reading first SSE line error = %v", err)
	}
	if !strings.Contains(firstLine, "chunk-1") {
		t.Fatalf("first SSE line = %q, want substring %q", firstLine, "chunk-1")
	}
	close(releaseChunk2)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("io.ReadAll(sse rest) error = %v", err)
	}
	if !strings.Contains(string(rest), "chunk-2") {
		t.Fatalf("rest of SSE stream = %q, want substring %q", string(rest), "chunk-2")
	}

	// JSON array mode (streamGenerateContent without alt=sse).
	arrReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+geminiHost+"/v1beta/models/gemini-stream-array:streamGenerateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"arr"}]}]}`))
	if err != nil {
		t.Fatalf("http.NewRequest(array) error = %v", err)
	}
	arrResp := doRoutedRequest(t, client, arrReq)
	arrBody, err := io.ReadAll(arrResp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll(array) error = %v", err)
	}
	if err := arrResp.Body.Close(); err != nil {
		t.Fatalf("arrResp.Body.Close() error = %v", err)
	}
	var arrChunks []modelendpoint.Response
	if err := json.Unmarshal(arrBody, &arrChunks); err != nil || len(arrChunks) != 2 {
		t.Fatalf("JSON array response = %s (err=%v), want 2 chunks", string(arrBody), err)
	}

	// Host returning single JSON for a streaming request wraps it as SSE.
	scReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+geminiHost+"/v1beta/models/gemini-shortcircuit:streamGenerateContent?alt=sse", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	if err != nil {
		t.Fatalf("http.NewRequest(shortcircuit) error = %v", err)
	}
	scResp := doRoutedRequest(t, client, scReq)
	scBody, err := io.ReadAll(scResp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll(shortcircuit) error = %v", err)
	}
	if err := scResp.Body.Close(); err != nil {
		t.Fatalf("scResp.Body.Close() error = %v", err)
	}
	if !strings.HasPrefix(scResp.Header.Get("Content-Type"), "text/event-stream") || !strings.Contains(string(scBody), `"blocked"`) {
		t.Fatalf("shortcircuit SSE response = %q %q, want text/event-stream with blocked", scResp.Header.Get("Content-Type"), string(scBody))
	}

	// Non-2xx error wrapped into Gemini error JSON.
	errReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+geminiHost+"/v1beta/models/gemini-error:generateContent", strings.NewReader(`{"contents":[]}`))
	if err != nil {
		t.Fatalf("http.NewRequest(error) error = %v", err)
	}
	errResp := doRoutedRequest(t, client, errReq)
	errBody, err := io.ReadAll(errResp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll(error) error = %v", err)
	}
	if err := errResp.Body.Close(); err != nil {
		t.Fatalf("errResp.Body.Close() error = %v", err)
	}
	if errResp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(errBody), "RESOURCE_EXHAUSTED") {
		t.Fatalf("error response = %d %s, want 429 RESOURCE_EXHAUSTED", errResp.StatusCode, string(errBody))
	}

	// GET /v1beta/models answered locally; Content-Encoding refused with 415.
	modelsReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+geminiHost+"/v1beta/models", nil)
	if err != nil {
		t.Fatalf("http.NewRequest(models) error = %v", err)
	}
	modelsResp := doRoutedRequest(t, client, modelsReq)
	if err := modelsResp.Body.Close(); err != nil {
		t.Fatalf("modelsResp.Body.Close() error = %v", err)
	}
	if modelsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1beta/models status = %d, want 200", modelsResp.StatusCode)
	}

	gzipReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+geminiHost+"/v1beta/models/gemini-2.5-flash:generateContent", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("http.NewRequest(gzip) error = %v", err)
	}
	gzipReq.Header.Set("Content-Encoding", "gzip")
	gzipResp := doRoutedRequest(t, client, gzipReq)
	if err := gzipResp.Body.Close(); err != nil {
		t.Fatalf("gzipResp.Body.Close() error = %v", err)
	}
	if gzipResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("gzip request status = %d, want 415", gzipResp.StatusCode)
	}

	multiCEReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+geminiHost+"/v1beta/models/gemini-2.5-flash:generateContent", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("http.NewRequest(multi Content-Encoding) error = %v", err)
	}
	multiCEReq.Header.Add("Content-Encoding", "")
	multiCEReq.Header.Add("Content-Encoding", "gzip")
	multiCEResp := doRoutedRequest(t, client, multiCEReq)
	if err := multiCEResp.Body.Close(); err != nil {
		t.Fatalf("multiCEResp.Body.Close() error = %v", err)
	}
	if multiCEResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("multi Content-Encoding request status = %d, want 415", multiCEResp.StatusCode)
	}
}

func TestRouterAnthropicTranslation(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		gotReq  modelendpoint.Request
		gotHdrs http.Header
	)
	chunk1Sent := make(chan struct{})
	releaseChunk2 := make(chan struct{})

	hostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var parsed modelendpoint.Request
		if err := json.Unmarshal(body, &parsed); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotReq = parsed
		gotHdrs = r.Header.Clone()
		mu.Unlock()

		switch parsed.Model {
		case "claude-error":
			http.Error(w, "denied by guardrail", http.StatusForbidden)
		case "claude-stream":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			if _, err := io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"pondering\",\"thought\":true,\"thoughtSignature\":\"c2lnMQ==\"}]}}],\"modelVersion\":\"claude-sonnet-4-5\"}\n\n"); err != nil {
				t.Errorf("writing SSE thinking error = %v", err)
			}
			flusher.Flush()
			close(chunk1Sent)
			<-releaseChunk2
			if _, err := io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"calling tool\"},{\"functionCall\":{\"name\":\"echo\",\"args\":{\"text\":\"hi\"}}}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":11,\"candidatesTokenCount\":7,\"totalTokenCount\":18}}\n\n"); err != nil {
				t.Errorf("writing SSE tool chunk error = %v", err)
			}
			flusher.Flush()
		default:
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hmm","thought":true},{"text":"done"},{"functionCall":{"name":"echo","args":{"text":"ok"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6,"totalTokenCount":16},"modelVersion":"claude-sonnet-4-5"}`); err != nil {
				t.Errorf("writing JSON response error = %v", err)
			}
		}
	}))
	t.Cleanup(hostSrv.Close)

	router, err := modelendpoint.NewRouter(modelendpoint.Config{
		URL:  hostSrv.URL + "/model",
		Task: func(key string) string { return "t-" + key },
	})
	if err != nil {
		t.Fatalf("NewRouter() error = %v, want nil", err)
	}
	t.Cleanup(router.CloseIdleConnections)

	const anthropicHost = "api.anthropic.com"
	client := newBoundaryClient(t, router, "ctx-a")
	imgB64 := base64.StdEncoding.EncodeToString([]byte("pngbytes"))
	reqBody := `{
		"model":"claude-sonnet-4-5",
		"max_tokens":512,
		"temperature":0.5,
		"top_p":0.9,
		"top_k":40,
		"stop_sequences":["END"],
		"system":"you are helpful",
		"thinking":{"type":"enabled","budget_tokens":1024},
		"tools":[{"name":"echo","description":"Echo text","input_schema":{"type":"object","properties":{"text":{"type":"string"}}}}],
		"tool_choice":{"type":"tool","name":"echo"},
		"messages":[
			{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + imgB64 + `"}}]},
			{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig0"},{"type":"tool_use","id":"toolu_1","name":"echo","input":{"text":"yo"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"echo: yo"}]}
		]
	}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("http.NewRequest() error = %v", err)
	}
	resp := doRoutedRequest(t, client, req)
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll() error = %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("resp.Body.Close() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/messages status = %d, want 200 (body=%s)", resp.StatusCode, string(respBody))
	}

	mu.Lock()
	snapReq := gotReq
	snapHdrs := gotHdrs
	mu.Unlock()
	if snapHdrs.Get(modelendpoint.HeaderProvider) != modelendpoint.ProviderAnthropic {
		t.Fatalf("%s = %q, want %q", modelendpoint.HeaderProvider, snapHdrs.Get(modelendpoint.HeaderProvider), modelendpoint.ProviderAnthropic)
	}
	var gotContents []*modelendpoint.Content
	if err := json.Unmarshal(snapReq.Contents, &gotContents); err != nil {
		t.Fatalf("json.Unmarshal(contents) error = %v", err)
	}
	if len(gotContents) != 3 {
		t.Fatalf("len(contents) = %d, want 3", len(gotContents))
	}
	if gotContents[0].Parts[1].InlineData == nil || string(gotContents[0].Parts[1].InlineData.Data) != "pngbytes" {
		t.Fatalf("image part = %+v, want inlineData pngbytes", gotContents[0].Parts[1])
	}
	if gotContents[1].Role != modelendpoint.RoleModel || string(gotContents[1].Parts[0].ThoughtSignature) != "sig0" {
		t.Fatalf("assistant content = %+v, want role model + thoughtSignature sig0", gotContents[1])
	}
	if gotContents[2].Parts[0].FunctionResponse == nil || gotContents[2].Parts[0].FunctionResponse.Name != "echo" {
		t.Fatalf("tool_result FunctionResponse = %+v, want resolved Name=echo", gotContents[2].Parts[0].FunctionResponse)
	}
	var gotCfg modelendpoint.GenerateConfig
	if err := json.Unmarshal(snapReq.Config, &gotCfg); err != nil {
		t.Fatalf("json.Unmarshal(config) error = %v", err)
	}
	if gotCfg.MaxOutputTokens != 512 || gotCfg.ThinkingConfig == nil || *gotCfg.ThinkingConfig.ThinkingBudget != 1024 {
		t.Fatalf("config = %+v, want maxOutputTokens=512 thinkingBudget=1024", gotCfg)
	}
	if len(gotCfg.Tools) != 1 || len(gotCfg.Tools[0].FunctionDeclarations) != 1 || gotCfg.Tools[0].FunctionDeclarations[0].Name != "echo" {
		t.Fatalf("config.Tools = %+v, want echo declaration", gotCfg.Tools)
	}
	if gotCfg.ToolConfig == nil || gotCfg.ToolConfig.FunctionCallingConfig == nil || gotCfg.ToolConfig.FunctionCallingConfig.Mode != "ANY" {
		t.Fatalf("config.ToolConfig = %+v, want mode ANY", gotCfg.ToolConfig)
	}
	if diff := cmp.Diff([]string{"echo"}, gotCfg.ToolConfig.FunctionCallingConfig.AllowedFunctionNames); diff != "" {
		t.Fatalf("AllowedFunctionNames wrong result (-want +got) diff = %s", diff)
	}

	var msgOut struct {
		Type       string           `json:"type"`
		StopReason string           `json:"stop_reason"`
		Content    []map[string]any `json:"content"`
		Usage      struct {
			InputTokens  int32 `json:"input_tokens"`
			OutputTokens int32 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &msgOut); err != nil {
		t.Fatalf("json.Unmarshal(Anthropic response) error = %v", err)
	}
	if msgOut.Type != "message" || msgOut.StopReason != "tool_use" || msgOut.Usage.InputTokens != 10 || msgOut.Usage.OutputTokens != 6 {
		t.Fatalf("Anthropic response = %+v, want message stop_reason=tool_use usage=10/6", msgOut)
	}
	if len(msgOut.Content) != 3 || msgOut.Content[2]["type"] != "tool_use" || msgOut.Content[2]["id"] == "" {
		t.Fatalf("Anthropic response content = %+v, want thinking, text, and tool_use with generated id", msgOut.Content)
	}

	// Incremental Anthropic SSE streaming.
	sseReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(`{"model":"claude-stream","stream":true,"messages":[{"role":"user","content":"go"}]}`))
	if err != nil {
		t.Fatalf("http.NewRequest(sse) error = %v", err)
	}
	sseResp := doRoutedRequest(t, client, sseReq)
	defer func() {
		if err := sseResp.Body.Close(); err != nil {
			t.Errorf("sseResp.Body.Close() error = %v", err)
		}
	}()
	if sseResp.StatusCode != http.StatusOK || !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("Anthropic SSE = %d %q, want 200 text/event-stream", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}
	<-chunk1Sent
	br := bufio.NewReader(sseResp.Body)
	var firstBuf strings.Builder
	for !strings.Contains(firstBuf.String(), "signature_delta") {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading first Anthropic SSE block error = %v (so far=%q)", err, firstBuf.String())
		}
		firstBuf.WriteString(line)
	}
	if !strings.Contains(firstBuf.String(), "thinking_delta") || !strings.Contains(firstBuf.String(), `"sig1"`) {
		t.Fatalf("first Anthropic SSE block = %q, want thinking_delta + signature sig1", firstBuf.String())
	}
	close(releaseChunk2)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("io.ReadAll(Anthropic SSE rest) error = %v", err)
	}
	fullStream := firstBuf.String() + string(rest)
	for _, want := range []string{`"type":"message_start"`, `"type":"text_delta"`, `"type":"tool_use"`, `"type":"input_json_delta"`, `"stop_reason":"tool_use"`, `"type":"message_stop"`} {
		if !strings.Contains(fullStream, want) {
			t.Fatalf("Anthropic SSE stream missing %s:\n%s", want, fullStream)
		}
	}

	// Non-2xx error + local endpoints.
	errReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(`{"model":"claude-error","messages":[]}`))
	if err != nil {
		t.Fatalf("http.NewRequest(error) error = %v", err)
	}
	errResp := doRoutedRequest(t, client, errReq)
	errBody, err := io.ReadAll(errResp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll(error) error = %v", err)
	}
	if err := errResp.Body.Close(); err != nil {
		t.Fatalf("errResp.Body.Close() error = %v", err)
	}
	if errResp.StatusCode != http.StatusForbidden || !strings.Contains(string(errBody), "permission_error") {
		t.Fatalf("Anthropic error response = %d %s, want 403 permission_error", errResp.StatusCode, string(errBody))
	}

	countReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+anthropicHost+"/v1/messages/count_tokens", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("http.NewRequest(count_tokens) error = %v", err)
	}
	countResp := doRoutedRequest(t, client, countReq)
	if err := countResp.Body.Close(); err != nil {
		t.Fatalf("countResp.Body.Close() error = %v", err)
	}
	if countResp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("POST /v1/messages/count_tokens status = %d, want 501", countResp.StatusCode)
	}
}

func TestRouterUnixSocketAndInterceptHosts(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(testutil.ShortTempDir(t), "model.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("net.Listen(unix) error = %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"over unix"}]},"finishReason":"STOP"}]}`); err != nil {
				t.Errorf("writing unix response error = %v", err)
			}
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("srv.Serve(unix) error = %v", err)
		}
	}()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("srv.Close() error = %v", err)
		}
	})

	mwNext, err := egress.NewMiddlewareRouter(egress.MiddlewareConfig{
		Entries: []egress.MiddlewareEntry{{Host: "api.github.com", URL: "http://127.0.0.1:9999"}},
	})
	if err != nil {
		t.Fatalf("NewMiddlewareRouter() error = %v", err)
	}
	t.Cleanup(mwNext.CloseIdleConnections)
	router, err := modelendpoint.NewRouter(modelendpoint.Config{
		URL:  "unix://" + sock,
		Next: mwNext,
	})
	if err != nil {
		t.Fatalf("NewRouter(unix) error = %v", err)
	}
	t.Cleanup(router.CloseIdleConnections)

	wantHosts := []string{"generativelanguage.googleapis.com", "api.anthropic.com", "api.github.com"}
	if diff := cmp.Diff(wantHosts, router.Hosts()); diff != "" {
		t.Fatalf("Router.Hosts() wrong result (-want +got) diff = %s", diff)
	}

	client := newBoundaryClient(t, router, "ctx-u")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:generateContent", bytes.NewReader([]byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)))
	if err != nil {
		t.Fatalf("http.NewRequest() error = %v", err)
	}
	resp := doRoutedRequest(t, client, req)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll() error = %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("resp.Body.Close() error = %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"over unix"`) {
		t.Fatalf("unix model endpoint response = %d %s, want 200 over unix", resp.StatusCode, string(body))
	}
}

func TestRouterTranslatesUnusualHostResponses(t *testing.T) {
	t.Parallel()
	bigText := strings.Repeat("x", 1<<20)
	hostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var parsed modelendpoint.Request
		if err := json.NewDecoder(r.Body).Decode(&parsed); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var body string
		switch parsed.Model {
		case "pretty-json":
			w.Header().Set("Content-Type", "application/json")
			body = "{\n  \"candidates\": [\n    {\"content\": {\"role\": \"model\", \"parts\": [{\"text\": \"hi\"}]}}\n  ]\n}\n"
		case "multi-line-event":
			w.Header().Set("Content-Type", "text/event-stream")
			body = "data: {\"candidates\": [\ndata: {\"content\": {\"role\": \"model\", \"parts\": [{\"text\": \"hi\"}]}}\ndata: ]}\n\n"
		case "many-events":
			w.Header().Set("Content-Type", "text/event-stream")
			var b strings.Builder
			for range modelendpoint.MaxBody>>20 + 1 {
				b.WriteString(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"` + bigText + `"}]}}]}` + "\n\n")
			}
			body = b.String()
		case "split-text":
			w.Header().Set("Content-Type", "text/event-stream")
			for _, part := range []string{`{"text":"a"}`, `{"text":"b"}`, `{"text":"t","thought":true}`, `{"text":"c"}`, `{"text":"d"}`} {
				body += `data: {"candidates":[{"content":{"role":"model","parts":[` + part + `]}}]}` + "\n\n"
			}
		case "signature-only":
			w.Header().Set("Content-Type", "text/event-stream")
			body = `data: {"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"c2ln"},{"functionCall":{"name":"echo","args":{}}}]},"finishReason":"STOP"}]}` + "\n\n"
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("writing the host response error = %v", err)
		}
	}))
	t.Cleanup(hostSrv.Close)
	router, err := modelendpoint.NewRouter(modelendpoint.Config{URL: hostSrv.URL})
	if err != nil {
		t.Fatalf("NewRouter() error = %v, want nil", err)
	}
	t.Cleanup(router.CloseIdleConnections)
	client := newBoundaryClient(t, router, "ctx-1")
	sseFramed := func(body string) error {
		for line := range strings.SplitSeq(body, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line == "" {
				continue
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				return fmt.Errorf("line %q isn't a data line", line)
			}
			if !json.Valid([]byte(data)) {
				return fmt.Errorf("data line %q isn't JSON", data)
			}
		}
		return nil
	}
	noTextBlock := func(body string) error {
		if strings.Contains(body, `"content_block":{"text":"","type":"text"}`) {
			return fmt.Errorf("the stream opens a text block for a part without text:\n%s", body)
		}
		return nil
	}
	mergedText := func(body string) error {
		var resp modelendpoint.Response
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			return err
		}
		var got []string
		for _, p := range resp.Candidates[0].Content.Parts {
			got = append(got, p.Text)
		}
		if diff := cmp.Diff([]string{"ab", "t", "cd"}, got); diff != "" {
			return fmt.Errorf("wrong parts (-want +got) diff = %s", diff)
		}
		return nil
	}
	tests := []struct {
		name       string
		url        string
		body       string
		wantStatus int
		check      func(string) error
	}{
		{
			name:       "pretty JSON as SSE",
			url:        "https://generativelanguage.googleapis.com/v1beta/models/pretty-json:streamGenerateContent?alt=sse",
			body:       `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			wantStatus: http.StatusOK,
			check:      sseFramed,
		},
		{
			name:       "multi-line event as SSE",
			url:        "https://generativelanguage.googleapis.com/v1beta/models/multi-line-event:streamGenerateContent?alt=sse",
			body:       `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			wantStatus: http.StatusOK,
			check:      sseFramed,
		},
		{
			name:       "events past the body limit",
			url:        "https://generativelanguage.googleapis.com/v1beta/models/many-events:generateContent",
			body:       `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "events merged into one response",
			url:        "https://generativelanguage.googleapis.com/v1beta/models/split-text:generateContent",
			body:       `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			wantStatus: http.StatusOK,
			check:      mergedText,
		},
		{
			name:       "signature-only part as Anthropic SSE",
			url:        "https://api.anthropic.com/v1/messages",
			body:       `{"model":"signature-only","stream":true,"messages":[{"role":"user","content":"go"}]}`,
			wantStatus: http.StatusOK,
			check:      noTextBlock,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.url, strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("http.NewRequest() error = %v", err)
			}

			resp := doRoutedRequest(t, client, req)
			body, err := io.ReadAll(resp.Body)
			if cerr := resp.Body.Close(); cerr != nil {
				t.Fatalf("resp.Body.Close() error = %v", cerr)
			}

			if err != nil {
				t.Fatalf("io.ReadAll() error = %v", err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("POST %s status = %d, want %d (body of %d bytes)", tc.url, resp.StatusCode, tc.wantStatus, len(body))
			}
			if tc.check != nil {
				if err := tc.check(string(body)); err != nil {
					t.Fatalf("POST %s body: %v", tc.url, err)
				}
			}
		})
	}
}
