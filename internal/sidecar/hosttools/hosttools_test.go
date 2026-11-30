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

package hosttools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/core/a2aserve"
	"github.com/a2aproject/a2a-serve/internal/sidecar/hosttools"
	"github.com/a2aproject/a2a-serve/internal/sidecar/refhost"
	"github.com/a2aproject/a2a-serve/internal/testutil"
)

var allHooks = hosttools.HookSupport{BeforeTool: true, AfterTool: true}

// serve serves h over HTTP for the test and returns its endpoint.
func serve(t *testing.T, h http.Handler) hosttools.Endpoint {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	ep, err := hosttools.Parse(srv.URL + "/mcp?token=secret-token")
	if err != nil {
		t.Fatalf("hosttools.Parse() error = %v", err)
	}
	return ep
}

// dial starts a session with ep and ends it at the end of the test.
func dial(t *testing.T, ep hosttools.Endpoint) *hosttools.Client {
	t.Helper()
	c, err := hosttools.Dial(t.Context(), ep, "test")
	if err != nil {
		t.Fatalf("hosttools.Dial() error = %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(context.Background()); err != nil {
			t.Errorf("Client.Close() error = %v", err)
		}
	})
	return c
}

// hooks returns the hooks of a session with ep, closed at the end of the
// test, with timeouts.
func hooks(t *testing.T, ep hosttools.Endpoint, timeouts hosttools.HookTimeouts) *hosttools.Hooks {
	t.Helper()
	h := hosttools.NewHooks(dial(t, ep), timeouts, slog.New(slog.DiscardHandler), nil)
	t.Cleanup(func() { h.Close(context.Background()) })
	return h
}

func TestParse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in       string
		wantURL  string
		wantName string
		wantErr  bool
	}{
		{in: "http://127.0.0.1:9000", wantURL: "http://127.0.0.1:9000/", wantName: "http://127.0.0.1:9000/"},
		{in: "https://tools.example/mcp?key=secret", wantURL: "https://tools.example/mcp?key=secret", wantName: "https://tools.example/mcp"},
		{in: "unix:///run/host/tools.sock", wantURL: "http://tools/", wantName: "unix:///run/host/tools.sock"},
		{in: "unix://tools.sock", wantErr: true},
		{in: "ftp://tools.example", wantErr: true},
		{in: "http://user:pass@tools.example", wantErr: true},
		{in: "tools.example:80", wantErr: true},
		{in: "http:///mcp", wantErr: true},
	}
	for _, tc := range tests {
		ep, err := hosttools.Parse(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("hosttools.Parse(%q) error = %v, want error %v", tc.in, err, tc.wantErr)
		}
		if err != nil {
			continue
		}
		if ep.URL() != tc.wantURL || ep.String() != tc.wantName {
			t.Fatalf("hosttools.Parse(%q) = URL %q, String %q, want %q and %q", tc.in, ep.URL(), ep.String(), tc.wantURL, tc.wantName)
		}
	}
}

func TestDialReadsTheHooks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cfg  refhost.ToolsConfig
		want hosttools.HookSupport
	}{
		{name: "both", cfg: refhost.ToolsConfig{Hooks: allHooks}, want: allHooks},
		{name: "after tool only", cfg: refhost.ToolsConfig{Hooks: hosttools.HookSupport{AfterTool: true}}, want: hosttools.HookSupport{AfterTool: true}},
		{name: "none", cfg: refhost.ToolsConfig{}, want: hosttools.HookSupport{}},
		{name: "event stream", cfg: refhost.ToolsConfig{Hooks: allHooks, Stream: true}, want: allHooks},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			host := refhost.NewTools(tc.cfg)
			c := dial(t, serve(t, host))
			if diff := cmp.Diff(tc.want, c.Hooks()); diff != "" {
				t.Fatalf("Client.Hooks() wrong result (-want +got) diff = %s", diff)
			}
			if got := len(host.Records("notifications/initialized")); got != 1 {
				t.Fatalf("host got %d notifications/initialized, want 1", got)
			}
		})
	}
}

func TestDialOverAUnixSocket(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(testutil.ShortTempDir(t), "tools.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks})}
	go func() {
		if err := srv.Serve(ln); err != http.ErrServerClosed {
			t.Errorf("Server.Serve() error = %v", err)
		}
	}()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
	})
	ep, err := hosttools.Parse("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := dial(t, ep).Call(t.Context(), "tools/list", nil, &res); err != nil || len(res.Tools) != 1 || res.Tools[0].Name != refhost.ToolName {
		t.Fatalf("Client.Call(tools/list) = %+v, %v, want the tool %s", res, err, refhost.ToolName)
	}
}

func TestDecide(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		answer hosttools.BeforeToolResult
		want   a2aserve.ToolDecision
		wantOK bool
	}{
		{name: "allow", answer: hosttools.BeforeToolResult{Decision: "allow"}, want: a2aserve.ToolDecision{Allow: true, Rule: "hooks/beforeTool"}, wantOK: true},
		{name: "deny", answer: hosttools.BeforeToolResult{Decision: "deny", Message: "use go test instead"}, want: a2aserve.ToolDecision{Rule: "hooks/beforeTool"}, wantOK: true},
		{name: "ask", answer: hosttools.BeforeToolResult{Decision: "ask"}},
		{name: "unknown decision denies", answer: hosttools.BeforeToolResult{Decision: "maybe"}, want: a2aserve.ToolDecision{Rule: "hooks/beforeTool failed"}, wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			host := refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks, Decide: func(hosttools.BeforeToolParams) hosttools.BeforeToolResult { return tc.answer }})
			h := hooks(t, serve(t, host), hosttools.DefaultHookTimeouts)
			got, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{ID: "t1", Kind: "execute", Title: "go test", Command: "go test ./...", ContextID: "c1", TaskID: "k1"})
			if err != nil || ok != tc.wantOK {
				t.Fatalf("Hooks.Decide() = %v, %v, want ok %v and no error", ok, err, tc.wantOK)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("Hooks.Decide() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestDecideSendsTheCall(t *testing.T) {
	t.Parallel()
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks})
	h := hooks(t, serve(t, host), hosttools.DefaultHookTimeouts)
	calls := []a2aserve.ToolCall{
		{ID: "t1", Kind: "execute", Title: "go test", Command: "go test ./...", Input: map[string]any{"command": "go test ./..."}, ContextID: "c1", TaskID: "k1"},
		{ID: "t2", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true, ContextID: "c1", TaskID: "k1"},
		{ID: "t3", Kind: "edit", Title: "Edit big.txt", Input: map[string]any{"content": strings.Repeat("a", 65<<10)}, ContextID: "c1", TaskID: "k1"},
	}
	for _, c := range calls {
		if _, _, err := h.Decide(t.Context(), c); err != nil {
			t.Fatalf("Hooks.Decide() error = %v", err)
		}
	}
	var got []map[string]any
	for _, r := range host.Records(hosttools.MethodBeforeTool) {
		var p map[string]any
		if err := json.Unmarshal(r.Params, &p); err != nil {
			t.Fatal(err)
		}
		got = append(got, p)
	}
	want := []map[string]any{
		{"context": "c1", "task": "k1", "call": map[string]any{"id": "t1", "kind": "execute", "title": "go test", "command": "go test ./...", "mcp": nil, "input": map[string]any{"command": "go test ./..."}}},
		{"context": "c1", "task": "k1", "call": map[string]any{"id": "t2", "kind": "other", "title": "host_echo", "command": nil, "mcp": "host.echo"}},
		{"context": "c1", "task": "k1", "call": map[string]any{"id": "t3", "kind": "edit", "title": "Edit big.txt", "command": nil, "mcp": nil}},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("hooks/beforeTool params wrong result (-want +got) diff = %s", diff)
	}
}

func TestDecideWithoutTheHookLeavesTheCall(t *testing.T) {
	t.Parallel()
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: hosttools.HookSupport{AfterTool: true}})
	h := hooks(t, serve(t, host), hosttools.DefaultHookTimeouts)
	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{ID: "t1", Kind: "execute"}); ok || err != nil {
		t.Fatalf("Hooks.Decide() = %v, %v, want false and no error", ok, err)
	}
	if got := host.Records(hosttools.MethodBeforeTool); len(got) != 0 {
		t.Fatalf("host got %d hooks/beforeTool, want none", len(got))
	}
}

// failing serves the MCP of refhost, but answers hooks/beforeTool with
// answer.
func failing(answer http.HandlerFunc) http.Handler {
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.Contains(string(body), hosttools.MethodBeforeTool) {
			answer(w, r)
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		host.ServeHTTP(w, r)
	})
}

func TestDecideDeniesWhenTheHookFails(t *testing.T) {
	t.Parallel()
	jsonAnswer := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, body); err != nil {
				return
			}
		}
	}
	tests := []struct {
		name   string
		answer http.HandlerFunc
	}{
		{name: "timeout", answer: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }},
		{name: "server error", answer: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) }},
		{name: "JSON-RPC error", answer: jsonAnswer(`{"jsonrpc":"2.0","id":2,"error":{"code":-32601,"message":"method not found"}}`)},
		{name: "not JSON", answer: jsonAnswer(`<html>`)},
		{name: "another ID", answer: jsonAnswer(`{"jsonrpc":"2.0","id":99,"result":{"decision":"allow"}}`)},
		{name: "no decision", answer: jsonAnswer(`{"jsonrpc":"2.0","id":2,"result":{}}`)},
		{name: "decision of another type", answer: jsonAnswer(`{"jsonrpc":"2.0","id":2,"result":{"decision":true}}`)},
		{name: "too large", answer: jsonAnswer(`{"jsonrpc":"2.0","id":2,"result":{"decision":"allow","message":"` + strings.Repeat("x", hosttools.MaxMessage) + `"}}`)},
		{name: "event stream without the answer", answer: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if _, err := io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\"}\n\n"); err != nil {
				return
			}
		}},
		{name: "plain text", answer: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			if _, err := io.WriteString(w, "allow"); err != nil {
				return
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := hooks(t, serve(t, failing(tc.answer)), hosttools.HookTimeouts{BeforeTool: 200 * time.Millisecond, AfterTool: time.Second})
			got, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{ID: "t1", Kind: "execute", Command: "go test"})
			want := a2aserve.ToolDecision{Rule: "hooks/beforeTool failed"}
			if err != nil || !ok || got != want {
				t.Fatalf("Hooks.Decide() = %+v, %v, %v, want %+v, true and no error", got, ok, err, want)
			}
		})
	}
}

func TestErrorsLeaveOutTheQuery(t *testing.T) {
	t.Parallel()
	ep := serve(t, failing(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) }))
	err := dial(t, ep).Call(t.Context(), hosttools.MethodBeforeTool, map[string]any{}, nil)
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("Client.Call() error = %v, want an error without the query of the URL", err)
	}
}

func TestCallStartsANewSessionWhenTheHostForgetsIt(t *testing.T) {
	t.Parallel()
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks})
	h := hooks(t, serve(t, host), hosttools.DefaultHookTimeouts)
	host.ForgetSessions()
	got, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{ID: "t1", Kind: "execute", Command: "ls"})
	if err != nil || !ok || !got.Allow {
		t.Fatalf("Hooks.Decide() after the host forgot the session = %+v, %v, %v, want allowed", got, ok, err)
	}
	if n := len(host.Records("initialize")); n != 2 {
		t.Fatalf("host got %d initialize, want 2", n)
	}
}

func TestToolDoneSendsAfterToolInOrder(t *testing.T) {
	t.Parallel()
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks, Stream: true})
	h := hosttools.NewHooks(dial(t, serve(t, host)), hosttools.DefaultHookTimeouts, slog.New(slog.DiscardHandler), nil)
	for _, id := range []string{"t1", "t2", "t3"} {
		h.ToolDone(t.Context(), a2aserve.ToolResult{ID: id, Kind: "execute", Title: "go test", Status: "completed", Output: "ok " + id, ContextID: "c1", TaskID: "k1"})
	}
	h.ToolDone(t.Context(), a2aserve.ToolResult{ID: "m1", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true, Status: "completed", Output: "hi", ContextID: "c1", TaskID: "k1"})
	h.Close(t.Context())
	h.ToolDone(t.Context(), a2aserve.ToolResult{ID: "late"})
	var got []hosttools.AfterToolParams
	for _, r := range host.Records(hosttools.MethodAfterTool) {
		var p hosttools.AfterToolParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			t.Fatal(err)
		}
		got = append(got, p)
	}
	var want []hosttools.AfterToolParams
	for _, id := range []string{"t1", "t2", "t3"} {
		want = append(want, hosttools.AfterToolParams{Context: "c1", Task: "k1", Call: hosttools.AfterCall{ID: id, Kind: "execute", Title: "go test", Status: "completed", Output: "ok " + id}})
	}
	want = append(want, hosttools.AfterToolParams{Context: "c1", Task: "k1", Call: hosttools.AfterCall{ID: "m1", Kind: "other", Title: "host_echo", MCP: "host.echo", Status: "completed", Output: "hi"}})
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("hooks/afterTool params wrong result (-want +got) diff = %s", diff)
	}
}

func TestToolDoneWithoutTheHookSendsNothing(t *testing.T) {
	t.Parallel()
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: hosttools.HookSupport{BeforeTool: true}})
	h := hosttools.NewHooks(dial(t, serve(t, host)), hosttools.DefaultHookTimeouts, slog.New(slog.DiscardHandler), nil)
	h.ToolDone(t.Context(), a2aserve.ToolResult{ID: "t1", Status: "completed"})
	h.Close(t.Context())
	if got := host.Records(hosttools.MethodAfterTool); len(got) != 0 {
		t.Fatalf("host got %d hooks/afterTool, want none", len(got))
	}
}

func TestDialFailsWithoutAnMCPServer(t *testing.T) {
	t.Parallel()
	ep := serve(t, http.NotFoundHandler())
	if _, err := hosttools.Dial(t.Context(), ep, "test"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("hosttools.Dial() error = %v, want a 404", err)
	}
}

func TestProxySendsRequestsToTheEndpoint(t *testing.T) {
	t.Parallel()
	got := make(chan string, 1)
	ep := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Host + " " + r.URL.RequestURI()
		w.WriteHeader(http.StatusNoContent)
	}))
	if ep.Path() != "/mcp" {
		t.Fatalf("Endpoint.Path() = %q, want /mcp", ep.Path())
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://tools.sidecar.internal/mcp?token=agent", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ep.Proxy().For("", nil).RoundTrip(req)
	if err != nil {
		t.Fatalf("Proxy().RoundTrip() error = %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(ep.URL())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := <-got, u.Host+" /mcp?token=secret-token"; got != want {
		t.Fatalf("Proxy().RoundTrip() reached the endpoint with %q, want %q", got, want)
	}
}

func TestProxyRefusesWhatIsNotTheEndpoint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		method, path string
		wantStatus   int
		wantReached  bool
	}{
		{method: http.MethodPost, path: "/mcp", wantStatus: http.StatusNoContent, wantReached: true},
		{method: http.MethodGet, path: "/mcp", wantStatus: http.StatusNoContent, wantReached: true},
		{method: http.MethodDelete, path: "/mcp", wantStatus: http.StatusNoContent, wantReached: true},
		{method: http.MethodGet, path: "/admin", wantStatus: http.StatusForbidden},
		{method: http.MethodPost, path: "/mcp/x", wantStatus: http.StatusForbidden},
		{method: http.MethodPost, path: "/MCP", wantStatus: http.StatusForbidden},
		{method: http.MethodPost, path: "/a/../mcp", wantStatus: http.StatusForbidden},
		{method: http.MethodPut, path: "/mcp", wantStatus: http.StatusMethodNotAllowed},
		{method: http.MethodOptions, path: "/mcp", wantStatus: http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			t.Parallel()
			reached := make(chan struct{}, 1)
			ep := serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached <- struct{}{}
				w.WriteHeader(http.StatusNoContent)
			}))
			req, err := http.NewRequestWithContext(t.Context(), tc.method, "http://tools.sidecar.internal"+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := ep.Proxy().For("", nil).RoundTrip(req)
			if err != nil {
				t.Fatalf("Proxy().RoundTrip() error = %v", err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.wantStatus || (len(reached) == 1) != tc.wantReached {
				t.Fatalf("Proxy().RoundTrip(%s %s) = %d, reached the endpoint %v, want %d and %v", tc.method, tc.path, resp.StatusCode, len(reached) == 1, tc.wantStatus, tc.wantReached)
			}
		})
	}
}

func TestProxyMarksTheSandboxOrigin(t *testing.T) {
	t.Parallel()
	got := make(chan http.Header, 1)
	ep := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://tools.sidecar.internal/mcp", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(hosttools.HeaderOrigin, hosttools.OriginSidecar)
	req.Header["A2a_Sidecar_Origin"] = []string{hosttools.OriginSidecar}
	req.Header.Set("A2A-Sidecar-Context", "another")
	req.Header.Set("X-Other", "kept")
	resp, err := ep.Proxy().For("", nil).RoundTrip(req)
	if err != nil {
		t.Fatalf("Proxy().RoundTrip() error = %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	h := <-got
	var sidecarHeaders []string
	for name, v := range h {
		if strings.HasPrefix(strings.ToLower(strings.ReplaceAll(name, "_", "-")), "a2a-sidecar-") {
			sidecarHeaders = append(sidecarHeaders, name+"="+strings.Join(v, ","))
		}
	}
	if diff := cmp.Diff([]string{http.CanonicalHeaderKey(hosttools.HeaderOrigin) + "=" + hosttools.OriginSandbox}, sidecarHeaders); diff != "" || h.Get("X-Other") != "kept" {
		t.Fatalf("headers that reached the endpoint wrong result (-want +got) diff = %s, X-Other %q", diff, h.Get("X-Other"))
	}
}

func TestProxySendsTheContextAndTask(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contextID   string
		task        func() string
		wantContext string
		wantTask    string
	}{
		{name: "turn in progress", contextID: "ctx-1", task: func() string { return "task-1" }, wantContext: "ctx-1", wantTask: "task-1"},
		{name: "no turn", contextID: "ctx-1", task: func() string { return "" }, wantContext: "ctx-1"},
		{name: "no task func", contextID: "ctx-1", wantContext: "ctx-1"},
		{name: "no context", task: func() string { return "task-1" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := make(chan http.Header, 1)
			ep := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got <- r.Header.Clone()
				w.WriteHeader(http.StatusNoContent)
			}))
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://tools.sidecar.internal/mcp", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(hosttools.HeaderContext, "spoofed")
			req.Header.Set(hosttools.HeaderTask, "spoofed")

			resp, err := ep.Proxy().For(tc.contextID, tc.task).RoundTrip(req)
			if err != nil {
				t.Fatalf("Proxy().For().RoundTrip() error = %v", err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}

			h := <-got
			if h.Get(hosttools.HeaderContext) != tc.wantContext || h.Get(hosttools.HeaderTask) != tc.wantTask {
				t.Fatalf("Proxy().For(%q).RoundTrip() sent context %q and task %q, want %q and %q", tc.contextID, h.Get(hosttools.HeaderContext), h.Get(hosttools.HeaderTask), tc.wantContext, tc.wantTask)
			}
		})
	}
}

func TestClientSendsTheSidecarOrigin(t *testing.T) {
	t.Parallel()
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks})
	var mu sync.Mutex
	var origins []string
	ep := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		origins = append(origins, r.Method+" "+r.Header.Get(hosttools.HeaderOrigin))
		mu.Unlock()
		host.ServeHTTP(w, r)
	}))
	c, err := hosttools.Dial(t.Context(), ep, "test")
	if err != nil {
		t.Fatalf("hosttools.Dial() error = %v", err)
	}
	if err := c.Close(t.Context()); err != nil {
		t.Fatalf("Client.Close() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if diff := cmp.Diff([]string{"POST a2a-serve-sidecar", "POST a2a-serve-sidecar", "DELETE a2a-serve-sidecar"}, origins); diff != "" {
		t.Fatalf("origins of the client's requests wrong result (-want +got) diff = %s", diff)
	}
}

func TestToolDoneStartsANewSessionWhenTheHostForgetsIt(t *testing.T) {
	t.Parallel()
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks})
	h := hosttools.NewHooks(dial(t, serve(t, host)), hosttools.DefaultHookTimeouts, slog.New(slog.DiscardHandler), nil)
	host.ForgetSessions()
	h.ToolDone(t.Context(), a2aserve.ToolResult{ID: "t1", Status: "completed"})
	h.ToolDone(t.Context(), a2aserve.ToolResult{ID: "t2", Status: "completed"})
	h.Close(t.Context())
	if got := len(host.Records(hosttools.MethodAfterTool)); got != 2 {
		t.Fatalf("host got %d hooks/afterTool after it forgot the session, want 2", got)
	}
	if got := len(host.Records("initialize")); got != 2 {
		t.Fatalf("host got %d initialize, want 2", got)
	}
}

func TestConcurrentCallsShareOneNewSession(t *testing.T) {
	t.Parallel()
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks})
	var mu sync.Mutex
	deletes := 0
	ep := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deletes++
			mu.Unlock()
		}
		host.ServeHTTP(w, r)
	}))
	h := hooks(t, ep, hosttools.DefaultHookTimeouts)
	host.ForgetSessions()
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan string, n)
	for i := range n {
		wg.Go(func() {
			got, ok, err := h.Decide(context.Background(), a2aserve.ToolCall{ID: fmt.Sprint("t", i), Kind: "execute", Command: "ls"})
			if err != nil || !ok || !got.Allow {
				errs <- fmt.Sprintf("Hooks.Decide() = %+v, %v, %v, want allowed", got, ok, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if got := len(host.Records("initialize")); got != 2 {
		t.Fatalf("host got %d initialize for %d calls after it forgot the session, want 2", got, n)
	}
	mu.Lock()
	defer mu.Unlock()
	if deletes != 1 {
		t.Fatalf("client ended %d sessions, want the replaced one ended once", deletes)
	}
}

func TestEndpointWithTokenAuthenticatesClientAndProxy(t *testing.T) {
	t.Parallel()
	const tok = "host-tools-token"
	host := refhost.NewTools(refhost.ToolsConfig{Hooks: allHooks, Token: tok})
	base := serve(t, host)

	if _, err := hosttools.Dial(t.Context(), base, "test"); err == nil {
		t.Fatalf("hosttools.Dial() without token error = nil, want 401")
	}
	ep, err := base.WithToken(tok)
	if err != nil {
		t.Fatalf("Endpoint.WithToken() error = %v", err)
	}
	c := dial(t, ep)
	if got := c.Hooks(); got != allHooks {
		t.Fatalf("Client.Hooks() = %+v, want %+v", got, allHooks)
	}

	proxyClient := &http.Client{Transport: ep.Proxy().For("", nil)}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://tools.sidecar.internal/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"agent"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(hosttools.HeaderToken, "spoofed-token")
	resp, err := proxyClient.Do(req)
	if err != nil {
		t.Fatalf("Endpoint.Proxy() initialize error = %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Error(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Endpoint.Proxy() initialize status = %d, want 200", resp.StatusCode)
	}

	if _, err := base.WithToken("bad\r\ntoken"); err == nil {
		t.Fatalf("Endpoint.WithToken(invalid) error = nil, want an error")
	}
}

func TestProxyWithApprovalsGatesToolsCall(t *testing.T) {
	t.Parallel()
	var decision string
	host := refhost.NewTools(refhost.ToolsConfig{
		Hooks: allHooks,
		Decide: func(hosttools.BeforeToolParams) hosttools.BeforeToolResult {
			return hosttools.BeforeToolResult{Decision: decision}
		},
	})
	ep := serve(t, host)
	approvals := hosttools.NewApprovals("host")
	h := hosttools.NewHooks(dial(t, ep), hosttools.DefaultHookTimeouts, slog.New(slog.DiscardHandler), approvals)
	t.Cleanup(func() { h.Close(context.Background()) })

	proxy := ep.ProxyWithApprovals(approvals)
	rt := proxy.For("ctx-1", func() string { return "task-1" })

	post := func(body string, extra map[string]string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://tools.sidecar.internal/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("Proxy.RoundTrip() error = %v", err)
		}
		t.Cleanup(func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("resp.Body.Close() error = %v", err)
			}
		})
		return resp
	}

	initResp := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"agent","version":"1"}}}`, nil)
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", initResp.StatusCode)
	}
	sid := map[string]string{"Mcp-Session-Id": initResp.Header.Get("Mcp-Session-Id")}

	listResp := post(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, sid)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("tools/list status = %d, want 200", listResp.StatusCode)
	}

	callBody := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"text":"hi"}}}`

	if resp := post(callBody, map[string]string{
		"Mcp-Session-Id":         sid["Mcp-Session-Id"],
		hosttools.HeaderCall:     "forged",
		hosttools.HeaderApproval: hosttools.ApprovalAlways,
	}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unapproved tools/call status = %d, want 403", resp.StatusCode)
	}
	if resp := post(`[`+callBody+`]`, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("batched tools/call status = %d, want 403", resp.StatusCode)
	}
	if resp := post(callBody, map[string]string{"Mcp-Session-Id": sid["Mcp-Session-Id"], "Content-Encoding": "gzip"}); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("gzip tools/call status = %d, want 415", resp.StatusCode)
	}
	big := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo","arguments":{"text":"` + strings.Repeat("a", hosttools.MaxMessage) + `"}}}`
	if resp := post(big, sid); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized tools/call status = %d, want 413", resp.StatusCode)
	}
	if got := len(host.Records("tools/call")); got != 0 {
		t.Fatalf("host got %d unapproved tools/call, want 0", got)
	}

	callInput := map[string]any{"text": "hi"}

	decision = hosttools.DecisionAllow
	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{ID: "call-allow", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true, Input: callInput, ContextID: "ctx-1", TaskID: "task-1"}); err != nil || !ok {
		t.Fatalf("Hooks.Decide(allow) = %v, %v, want ok and no error", ok, err)
	}
	if resp := post(callBody, map[string]string{
		"Mcp-Session-Id":         sid["Mcp-Session-Id"],
		hosttools.HeaderApproval: hosttools.ApprovalAlways,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("approved tools/call status = %d, want 200", resp.StatusCode)
	}
	if resp := post(callBody, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("replayed once tools/call status = %d, want 403", resp.StatusCode)
	}

	decision = hosttools.DecisionAsk
	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{ID: "call-ask-once", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true, Input: callInput, ContextID: "ctx-1", TaskID: "task-1"}); err != nil || ok {
		t.Fatalf("Hooks.Decide(ask) = %v, %v, want false and no error", ok, err)
	}
	if resp := post(callBody, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unresolved ask tools/call status = %d, want 403", resp.StatusCode)
	}
	approvals.ResolveAsk("ctx-1", "call-ask-once", true, false)
	if resp := post(callBody, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("resolved ask once tools/call status = %d, want 200", resp.StatusCode)
	}
	if resp := post(callBody, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("replayed resolved ask once tools/call status = %d, want 403", resp.StatusCode)
	}

	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{ID: "call-ask-reject", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true, Input: callInput, ContextID: "ctx-1", TaskID: "task-1"}); err != nil || ok {
		t.Fatalf("Hooks.Decide(ask reject) = %v, %v, want false and no error", ok, err)
	}
	approvals.ResolveAsk("ctx-1", "call-ask-reject", false, false)
	if resp := post(callBody, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("rejected ask tools/call status = %d, want 403", resp.StatusCode)
	}

	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{ID: "call-ask-always", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true, Input: callInput, ContextID: "ctx-1", TaskID: "task-1"}); err != nil || ok {
		t.Fatalf("Hooks.Decide(ask always) = %v, %v, want false and no error", ok, err)
	}
	approvals.ResolveAsk("ctx-1", "call-ask-always", true, true)
	if resp := post(callBody, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("first always tools/call status = %d, want 200", resp.StatusCode)
	}
	approvals.ClearTurn("ctx-1")
	if resp := post(callBody, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("second always tools/call after ClearTurn status = %d, want 200", resp.StatusCode)
	}

	type callApproval struct {
		Call     string
		Approval string
	}
	var gotCalls []callApproval
	for _, r := range host.Records("tools/call") {
		gotCalls = append(gotCalls, callApproval{Call: r.Call, Approval: r.Approval})
	}
	wantCalls := []callApproval{
		{Call: "call-allow", Approval: hosttools.ApprovalOnce},
		{Call: "call-ask-once", Approval: hosttools.ApprovalOnce},
		{Call: "call-ask-always", Approval: hosttools.ApprovalAlways},
		{Call: "call-ask-always", Approval: hosttools.ApprovalAlways},
	}
	if diff := cmp.Diff(wantCalls, gotCalls); diff != "" {
		t.Fatalf("%s/%s on forwarded tools/call wrong result (-want +got) diff = %s", hosttools.HeaderCall, hosttools.HeaderApproval, diff)
	}
	if listRecords := host.Records("tools/list"); len(listRecords) != 1 || listRecords[0].Call != "" || listRecords[0].Approval != "" {
		t.Fatalf("tools/list headers = %+v, want empty Call and Approval", listRecords)
	}
}

func TestProxyWithApprovalsRejectsAmbiguousJSONAndMultiContentEncoding(t *testing.T) {
	t.Parallel()
	reached := 0
	var mu sync.Mutex
	ep := serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		reached++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	approvals := hosttools.NewApprovals("host")
	approvals.AllowOnce("ctx-1", "echo", "call-echo", nil)

	rt := ep.ProxyWithApprovals(approvals).For("ctx-1", func() string { return "task-1" })

	tests := []struct {
		name            string
		body            string
		contentEncoding []string
		wantStatus      int
	}{
		{
			name:       "case-colliding Method key hides tools/call",
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","Method":"ping","params":{"name":"deploy_service","arguments":{}}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "duplicate method key hides tools/call",
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","method":"ping","params":{"name":"deploy_service","arguments":{}}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "case-colliding Name key swaps tool name to approved echo",
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"deploy_service","Name":"echo","arguments":{}}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "duplicate name key swaps tool name to approved echo",
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"deploy_service","name":"echo","arguments":{}}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "case-colliding Params key swaps params to approved echo",
			body:       `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"deploy_service"},"Params":{"name":"echo"}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unicode EqualFold key on params",
			body:       "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"deploy_service\"},\"param\u017f\":{\"name\":\"echo\"}}",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "batch element with case-colliding Method key",
			body:       `[{"jsonrpc":"2.0","id":1,"method":"tools/call","Method":"ping","params":{"name":"deploy_service"}}]`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "trailing JSON value after ping",
			body:       `{"jsonrpc":"2.0","id":1,"method":"ping"}{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"deploy_service"}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "top-level null",
			body:       `null`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:            "second Content-Encoding header after empty first value",
			body:            `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`,
			contentEncoding: []string{"", "gzip"},
			wantStatus:      http.StatusUnsupportedMediaType,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://tools.sidecar.internal/mcp", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			for _, ce := range tc.contentEncoding {
				req.Header.Add("Content-Encoding", ce)
			}
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatalf("Proxy.RoundTrip() error = %v", err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("Proxy.RoundTrip() = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
		})
	}

	mu.Lock()
	gotReached := reached
	mu.Unlock()
	if gotReached != 0 {
		t.Fatalf("host received %d rejected requests, want 0", gotReached)
	}

	// Ensure none of the rejected payloads consumed the approved echo grant.
	id, scope, ok := approvals.Consume("ctx-1", "echo", nil)
	if !ok || id != "call-echo" || scope != hosttools.ApprovalOnce {
		t.Fatalf("Approvals.Consume(echo) = (%q, %q, %v), want (%q, %q, true)", id, scope, ok, "call-echo", hosttools.ApprovalOnce)
	}
}

func TestProxyWithApprovalsBindsCallArguments(t *testing.T) {
	t.Parallel()
	var decision string
	host := refhost.NewTools(refhost.ToolsConfig{
		Hooks: allHooks,
		Decide: func(hosttools.BeforeToolParams) hosttools.BeforeToolResult {
			return hosttools.BeforeToolResult{Decision: decision}
		},
	})
	ep := serve(t, host)
	approvals := hosttools.NewApprovals("host")
	h := hosttools.NewHooks(dial(t, ep), hosttools.DefaultHookTimeouts, slog.New(slog.DiscardHandler), approvals)
	t.Cleanup(func() { h.Close(context.Background()) })

	proxy := ep.ProxyWithApprovals(approvals)
	rt := proxy.For("ctx-1", func() string { return "task-1" })

	post := func(body string, sid string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://tools.sidecar.internal/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("Proxy.RoundTrip() error = %v", err)
		}
		t.Cleanup(func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("resp.Body.Close() error = %v", err)
			}
		})
		return resp
	}

	initResp := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"agent","version":"1"}}}`, "")
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", initResp.StatusCode)
	}
	sid := initResp.Header.Get("Mcp-Session-Id")

	decision = hosttools.DecisionAllow
	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{
		ID: "call-staging-allow", Kind: "other", Title: "host_deploy_service", Tool: "host.deploy_service", MCP: true,
		Input: map[string]any{"service": "staging", "replicas": 2}, ContextID: "ctx-1", TaskID: "task-1",
	}); err != nil || !ok {
		t.Fatalf("Hooks.Decide(allow staging) = %v, %v, want ok and no error", ok, err)
	}

	mismatched := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{
			name:       "substituted service argument",
			body:       `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"deploy_service","arguments":{"service":"production","replicas":2}}}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "missing argument",
			body:       `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"deploy_service","arguments":{"service":"staging"}}}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "extra argument",
			body:       `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"deploy_service","arguments":{"service":"staging","replicas":2,"force":true}}}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "omitted arguments",
			body:       `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"deploy_service"}}`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "duplicate argument key",
			body:       `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"deploy_service","arguments":{"service":"production","service":"staging","replicas":2}}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "case-folded arguments key",
			body:       `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"deploy_service","Arguments":{"service":"staging","replicas":2}}}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unicode EqualFold arguments key",
			body:       "{\"jsonrpc\":\"2.0\",\"id\":8,\"method\":\"tools/call\",\"params\":{\"name\":\"deploy_service\",\"argument\u017f\":{\"service\":\"staging\",\"replicas\":2}}}",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "non-object arguments",
			body:       `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"deploy_service","arguments":["staging"]}}`,
			wantStatus: http.StatusBadRequest,
		},
	}
	for _, tc := range mismatched {
		if resp := post(tc.body, sid); resp.StatusCode != tc.wantStatus {
			t.Fatalf("%s status = %d, want %d", tc.name, resp.StatusCode, tc.wantStatus)
		}
	}
	if got := len(host.Records("tools/call")); got != 0 {
		t.Fatalf("host got %d mismatched tools/call, want 0", got)
	}

	if resp := post(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"deploy_service","arguments":{"replicas": 2.0, "service": "staging"}}}`, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("matching staging tools/call with reordered keys status = %d, want 200", resp.StatusCode)
	}

	decision = hosttools.DecisionAsk
	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{
		ID: "call-staging-ask", Kind: "other", Title: "host_deploy_service", Tool: "host.deploy_service", MCP: true,
		Input: map[string]any{"service": "staging"}, ContextID: "ctx-1", TaskID: "task-1",
	}); err != nil || ok {
		t.Fatalf("Hooks.Decide(ask staging) = %v, %v, want false and no error", ok, err)
	}
	approvals.ResolveAsk("ctx-1", "call-staging-ask", true, false)
	if resp := post(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"deploy_service","arguments":{"service":"production"}}}`, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("ask once substituted service status = %d, want 403", resp.StatusCode)
	}
	if resp := post(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"deploy_service","arguments":{"service":"staging"}}}`, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("ask once matching service status = %d, want 200", resp.StatusCode)
	}

	decision = hosttools.DecisionAllow
	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{
		ID: "call-empty-1", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true,
		ContextID: "ctx-1", TaskID: "task-1",
	}); err != nil || !ok {
		t.Fatalf("Hooks.Decide(allow empty) = %v, %v, want ok and no error", ok, err)
	}
	if resp := post(`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"echo","arguments":{"text":"smuggled"}}}`, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("smuggled args on empty approval status = %d, want 403", resp.StatusCode)
	}
	if resp := post(`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"echo"}}`, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("empty args on nil approval status = %d, want 200", resp.StatusCode)
	}
	approvals.AllowOnce("ctx-1", "echo", "call-empty-2", map[string]any{})
	if resp := post(`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"echo","arguments":null}}`, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("null args on empty-object approval status = %d, want 200", resp.StatusCode)
	}
	approvals.AllowOnce("ctx-1", "echo", "call-unencodable", make(chan int))
	if resp := post(`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"echo","arguments":{}}}`, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unencodable input approval status = %d, want 403", resp.StatusCode)
	}

	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{
		ID: "call-q-a", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true,
		Input: map[string]any{"text": "a"}, ContextID: "ctx-1", TaskID: "task-1",
	}); err != nil || !ok {
		t.Fatalf("Hooks.Decide(allow a) = %v, %v, want ok and no error", ok, err)
	}
	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{
		ID: "call-q-b", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true,
		Input: map[string]any{"text": "b"}, ContextID: "ctx-1", TaskID: "task-1",
	}); err != nil || !ok {
		t.Fatalf("Hooks.Decide(allow b) = %v, %v, want ok and no error", ok, err)
	}
	if resp := post(`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"echo","arguments":{"text":"b"}}}`, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("out-of-order queued b status = %d, want 200", resp.StatusCode)
	}
	if resp := post(`{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"echo","arguments":{"text":"c"}}}`, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unapproved c while a is queued status = %d, want 403", resp.StatusCode)
	}
	if resp := post(`{"jsonrpc":"2.0","id":17,"method":"tools/call","params":{"name":"echo","arguments":{"text":"a"}}}`, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("remaining queued a status = %d, want 200", resp.StatusCode)
	}

	largeText := strings.Repeat("x", 70<<10)
	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{
		ID: "call-large", Kind: "other", Title: "host_echo", Tool: "host.echo", MCP: true,
		Input: map[string]any{"text": largeText}, ContextID: "ctx-1", TaskID: "task-1",
	}); err != nil || !ok {
		t.Fatalf("Hooks.Decide(allow large) = %v, %v, want ok and no error", ok, err)
	}
	if resp := post(`{"jsonrpc":"2.0","id":18,"method":"tools/call","params":{"name":"echo","arguments":{"text":"other"}}}`, sid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("mismatched args on oversized input approval status = %d, want 403", resp.StatusCode)
	}
	if resp := post(`{"jsonrpc":"2.0","id":19,"method":"tools/call","params":{"name":"echo","arguments":{"text":"`+largeText+`"}}}`, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("matching oversized input approval status = %d, want 200", resp.StatusCode)
	}

	decision = hosttools.DecisionAsk
	if _, ok, err := h.Decide(t.Context(), a2aserve.ToolCall{
		ID: "call-always", Kind: "other", Title: "host_deploy_service", Tool: "host.deploy_service", MCP: true,
		Input: map[string]any{"service": "staging"}, ContextID: "ctx-1", TaskID: "task-1",
	}); err != nil || ok {
		t.Fatalf("Hooks.Decide(ask always) = %v, %v, want false and no error", ok, err)
	}
	approvals.ResolveAsk("ctx-1", "call-always", true, true)
	if resp := post(`{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"deploy_service","arguments":{"service":"production"}}}`, sid); resp.StatusCode != http.StatusOK {
		t.Fatalf("always approval with new args status = %d, want 200", resp.StatusCode)
	}

	type callApproval struct {
		Call     string
		Approval string
	}
	var gotCalls []callApproval
	for _, r := range host.Records("tools/call") {
		gotCalls = append(gotCalls, callApproval{Call: r.Call, Approval: r.Approval})
	}
	wantCalls := []callApproval{
		{Call: "call-staging-allow", Approval: hosttools.ApprovalOnce},
		{Call: "call-staging-ask", Approval: hosttools.ApprovalOnce},
		{Call: "call-empty-1", Approval: hosttools.ApprovalOnce},
		{Call: "call-empty-2", Approval: hosttools.ApprovalOnce},
		{Call: "call-q-b", Approval: hosttools.ApprovalOnce},
		{Call: "call-q-a", Approval: hosttools.ApprovalOnce},
		{Call: "call-large", Approval: hosttools.ApprovalOnce},
		{Call: "call-always", Approval: hosttools.ApprovalAlways},
	}
	if diff := cmp.Diff(wantCalls, gotCalls); diff != "" {
		t.Fatalf("%s/%s on forwarded tools/call wrong result (-want +got) diff = %s", hosttools.HeaderCall, hosttools.HeaderApproval, diff)
	}
}
