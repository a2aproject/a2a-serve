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

package agentsrv

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/auth"
	"github.com/a2aproject/a2a-serve/internal/contacts"
	"github.com/a2aproject/a2a-serve/internal/jsonhttp"
	"github.com/a2aproject/a2a-serve/internal/store"
)

// a2aErrorBody is what a test checks of an A2A error response.
type a2aErrorBody struct {
	Status  int
	Code    int
	Reason  string
	Message string
}

// readA2AError decodes the error body of resp as JSON-RPC when jsonrpc is
// set, and as a REST google.rpc.Status otherwise.
func readA2AError(t *testing.T, resp *http.Response, jsonrpc bool) a2aErrorBody {
	t.Helper()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the body error = %v", err)
	}
	type errorInfo struct {
		Reason string `json:"reason"`
	}
	var body struct {
		JSONRPC string `json:"jsonrpc"`
		Error   struct {
			Code    int         `json:"code"`
			Message string      `json:"message"`
			Data    []errorInfo `json:"data"`
			Details []errorInfo `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatalf("decoding %s error = %v", data, err)
	}
	info := body.Error.Details
	if jsonrpc {
		if body.JSONRPC != "2.0" {
			t.Fatalf("body %s isn't a JSON-RPC response", data)
		}
		info = body.Error.Data
	}
	got := a2aErrorBody{Status: resp.StatusCode, Code: body.Error.Code, Message: body.Error.Message}
	if len(info) > 0 {
		got.Reason = info[len(info)-1].Reason
	}
	return got
}

func TestA2AErrorBodies(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	owner := "Bearer " + ts.pair("me", auth.RoleOwner)
	// A connection the transport dialed but didn't use holds up the
	// server's shutdown for 5s, so this client closes its own.
	client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	t.Cleanup(client.CloseIdleConnections)
	tooLarge := `{"padding":"` + strings.Repeat("a", jsonhttp.MaxBody) + `"}`
	tests := []struct {
		name      string
		auth      string
		hops      string
		body      string
		chunked   bool
		wantRPC   a2aErrorBody
		wantREST  a2aErrorBody
		wantInMsg string
	}{
		{
			name:      "no token",
			body:      listTasksRPC,
			wantRPC:   a2aErrorBody{Status: http.StatusUnauthorized, Code: -31401, Reason: "UNAUTHENTICATED"},
			wantREST:  a2aErrorBody{Status: http.StatusUnauthorized, Code: http.StatusUnauthorized, Reason: "UNAUTHENTICATED"},
			wantInMsg: "this agent needs a token",
		},
		{
			name:      "unknown token",
			auth:      "Bearer " + auth.TokenPrefix + "revoked",
			body:      listTasksRPC,
			wantRPC:   a2aErrorBody{Status: http.StatusUnauthorized, Code: -31401, Reason: "UNAUTHENTICATED"},
			wantREST:  a2aErrorBody{Status: http.StatusUnauthorized, Code: http.StatusUnauthorized, Reason: "UNAUTHENTICATED"},
			wantInMsg: "this agent doesn't recognize the token, which may be mistyped, revoked or replaced; ask the agent's owner for a pairing code",
		},
		{
			name:      "unknown token of an agent",
			auth:      "Bearer " + auth.TokenPrefix + "revoked",
			hops:      "1",
			body:      listTasksRPC,
			wantRPC:   a2aErrorBody{Status: http.StatusUnauthorized, Code: -31401, Reason: "UNAUTHENTICATED"},
			wantREST:  a2aErrorBody{Status: http.StatusUnauthorized, Code: http.StatusUnauthorized, Reason: "UNAUTHENTICATED"},
			wantInMsg: "which may be mistyped, revoked or replaced; to pair, this agent's owner runs `a2a-serve pair invite <name>`, and the calling agent's owner adds the code with `a2a-serve contact add " + ts.srv.rt.Config().Name + " --url " + ts.localURL() + " --code <code>`",
		},
		{
			name:      "body too large",
			auth:      owner,
			body:      tooLarge,
			wantRPC:   a2aErrorBody{Status: http.StatusRequestEntityTooLarge, Code: -32600, Reason: "INVALID_REQUEST"},
			wantREST:  a2aErrorBody{Status: http.StatusRequestEntityTooLarge, Code: http.StatusRequestEntityTooLarge, Reason: "INVALID_REQUEST"},
			wantInMsg: "request body too large",
		},
		{
			name:      "chunked body too large",
			auth:      owner,
			body:      tooLarge,
			chunked:   true,
			wantRPC:   a2aErrorBody{Status: http.StatusRequestEntityTooLarge, Code: -32600, Reason: "INVALID_REQUEST"},
			wantREST:  a2aErrorBody{Status: http.StatusRequestEntityTooLarge, Code: http.StatusRequestEntityTooLarge, Reason: "INVALID_REQUEST"},
			wantInMsg: "request body too large",
		},
	}
	for _, tc := range tests {
		for _, jsonrpc := range []bool{true, false} {
			path, want := "/message:send", tc.wantREST
			if jsonrpc {
				path, want = "/", tc.wantRPC
			}
			t.Run(tc.name+" "+path, func(t *testing.T) {
				t.Parallel()
				header := http.Header{"Content-Type": {"application/json"}}
				if tc.auth != "" {
					header.Set("Authorization", tc.auth)
				}
				if tc.hops != "" {
					header.Set(auth.HeaderHops, tc.hops)
				}
				var resp *http.Response
				if len(tc.body) > jsonhttp.MaxBody && !tc.chunked {
					resp = postHeaders(t, ts.localURL()+path, header, len(tc.body))
				} else {
					var body io.Reader = strings.NewReader(tc.body)
					if tc.chunked {
						body = io.MultiReader(body)
					}
					req, err := http.NewRequest(http.MethodPost, ts.localURL()+path, body)
					if err != nil {
						t.Fatal(err)
					}
					req.Header = header
					if resp, err = client.Do(req); err != nil {
						t.Fatalf("POST %s error = %v", path, err)
					}
				}
				defer func() {
					if err := resp.Body.Close(); err != nil {
						t.Errorf("closing the body: %v", err)
					}
				}()

				got := readA2AError(t, resp, jsonrpc)

				if !strings.Contains(got.Message, tc.wantInMsg) {
					t.Fatalf("POST %s message = %q, want it to contain %q", path, got.Message, tc.wantInMsg)
				}
				got.Message = ""
				if diff := cmp.Diff(want, got); diff != "" {
					t.Fatalf("POST %s wrong result (-want +got) diff = %s", path, diff)
				}
			})
		}
	}
}

func TestClientSeesUnauthorizedHint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ts := startServer(t, serverOpts{})
	hc := contacts.TokenClient(testHTTP, store.Contact{URL: ts.localURL(), Token: auth.TokenPrefix + "revoked"})
	card, err := agentcard.NewResolver(hc).Resolve(ctx, ts.localURL())
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	tests := []struct {
		name      string
		transport a2aclient.FactoryOption
		call      func(*a2aclient.Client) error
	}{
		{
			name:      "REST",
			transport: a2aclient.WithRESTTransport(hc),
			call: func(c *a2aclient.Client) error {
				_, err := c.ListTasks(ctx, &a2a.ListTasksRequest{})
				return err
			},
		},
		{
			name:      "JSON-RPC",
			transport: a2aclient.WithJSONRPCTransport(hc),
			call: func(c *a2aclient.Client) error {
				_, err := c.ListTasks(ctx, &a2a.ListTasksRequest{})
				return err
			},
		},
		{
			name:      "JSON-RPC stream",
			transport: a2aclient.WithJSONRPCTransport(hc),
			call: func(c *a2aclient.Client) error {
				for _, err := range c.SendStreamingMessage(ctx, &a2a.SendMessageRequest{Message: userText("hello", "", "")}) {
					if err != nil {
						return err
					}
				}
				return nil
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithDefaultsDisabled(), tc.transport)
			if err != nil {
				t.Fatalf("NewFromCard() error = %v", err)
			}
			t.Cleanup(func() {
				if err := c.Destroy(); err != nil {
					t.Errorf("Destroy() error = %v", err)
				}
			})

			err = tc.call(c)

			if !errors.Is(err, a2a.ErrUnauthenticated) || !strings.Contains(err.Error(), "this agent doesn't recognize the token") {
				t.Fatalf("client call error = %v, want %v with the server's hint", err, a2a.ErrUnauthenticated)
			}
		})
	}
}

func TestNodeBodyTooLargeIsA2AError(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	addNode(t, ts, "grok", 0)
	owner := "Bearer " + ts.pair("me", auth.RoleOwner)
	tooLarge := `{"padding":"` + strings.Repeat("a", jsonhttp.MaxBody) + `"}`
	header := http.Header{"Content-Type": {"application/json"}, "Authorization": {owner}}
	tests := []struct {
		name    string
		path    string
		chunked bool
		want    a2aErrorBody
	}{
		{name: "JSON-RPC", path: "/n/grok", want: a2aErrorBody{Status: http.StatusRequestEntityTooLarge, Code: -32600, Reason: "INVALID_REQUEST"}},
		{name: "JSON-RPC chunked", path: "/n/grok", chunked: true, want: a2aErrorBody{Status: http.StatusRequestEntityTooLarge, Code: -32600, Reason: "INVALID_REQUEST"}},
		{name: "REST", path: "/n/grok/message:send", want: a2aErrorBody{Status: http.StatusRequestEntityTooLarge, Code: http.StatusRequestEntityTooLarge, Reason: "INVALID_REQUEST"}},
		{name: "REST chunked", path: "/n/grok/message:send", chunked: true, want: a2aErrorBody{Status: http.StatusRequestEntityTooLarge, Code: http.StatusRequestEntityTooLarge, Reason: "INVALID_REQUEST"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var resp *http.Response
			if tc.chunked {
				req, err := http.NewRequest(http.MethodPost, ts.localURL()+tc.path, io.MultiReader(strings.NewReader(tooLarge)))
				if err != nil {
					t.Fatal(err)
				}
				req.Header = header.Clone()
				if resp, err = testHTTP.Do(req); err != nil {
					t.Fatalf("POST %s error = %v", tc.path, err)
				}
			} else {
				resp = postHeaders(t, ts.localURL()+tc.path, header, len(tooLarge))
			}
			defer func() {
				if err := resp.Body.Close(); err != nil {
					t.Errorf("closing the body: %v", err)
				}
			}()

			got := readA2AError(t, resp, tc.path == "/n/grok")

			got.Message = ""
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("POST %s wrong result (-want +got) diff = %s", tc.path, diff)
			}
		})
	}
}

func TestListTasksRefusesUnknownStatus(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	owner := "Bearer " + ts.pair("me", auth.RoleOwner)
	tests := []struct {
		name    string
		method  string
		path    string
		body    string
		jsonrpc bool
		want    a2aErrorBody
	}{
		{
			name: "JSON-RPC", method: http.MethodPost, path: "/", jsonrpc: true,
			body: `{"jsonrpc":"2.0","id":7,"method":"ListTasks","params":{"status":"TASK_STATE_BOGUS"}}`,
			want: a2aErrorBody{Status: http.StatusBadRequest, Code: -32602, Reason: "INVALID_PARAMS"},
		},
		{
			name: "REST", method: http.MethodGet, path: "/tasks?status=TASK_STATE_BOGUS",
			want: a2aErrorBody{Status: http.StatusBadRequest, Code: http.StatusBadRequest, Reason: "INVALID_PARAMS"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequest(tc.method, ts.localURL()+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header = http.Header{"Content-Type": {"application/json"}, "Authorization": {owner}, "A2a-Version": {"1.0"}}
			resp, err := testHTTP.Do(req)
			if err != nil {
				t.Fatalf("%s %s error = %v", tc.method, tc.path, err)
			}
			defer func() {
				if err := resp.Body.Close(); err != nil {
					t.Errorf("closing the body: %v", err)
				}
			}()

			got := readA2AError(t, resp, tc.jsonrpc)

			if !strings.Contains(got.Message, `unknown task state "TASK_STATE_BOGUS"`) {
				t.Fatalf("%s %s message = %q, want it to name the unknown state", tc.method, tc.path, got.Message)
			}
			got.Message = ""
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("%s %s wrong result (-want +got) diff = %s", tc.method, tc.path, diff)
			}
		})
	}
}

func TestListTasksFiltersByKnownStatus(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	send(t, c, userText("hello", "", ""))

	res, err := c.ListTasks(t.Context(), &a2a.ListTasksRequest{Status: a2a.TaskStateWorking})
	if err != nil {
		t.Fatalf("ListTasks() error = %v", err)
	}

	if len(res.Tasks) != 0 {
		t.Fatalf("ListTasks(working) = %d tasks, want none", len(res.Tasks))
	}
}
