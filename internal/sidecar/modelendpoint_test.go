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

package sidecar_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/sidecar/modelendpoint"
	"github.com/a2aproject/a2a-serve/internal/sidecar/serve"
	"github.com/a2aproject/a2a-serve/internal/testutil"
)

func TestModelEndpointInBwrapSandbox(t *testing.T) {
	t.Parallel()
	bin := bwrapTestEnv(t)
	dir := testutil.ShortTempDir(t)

	const hostToken = "bwrap-model-host-token"
	var (
		mu   sync.Mutex
		seen []string
	)
	hostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var req modelendpoint.Request
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		seen = append(seen, r.Header.Get(modelendpoint.HeaderProvider)+":"+req.Model+":"+r.Header.Get(modelendpoint.HeaderContext)+":"+r.Header.Get(modelendpoint.HeaderTask)+":"+r.Header.Get(modelendpoint.HeaderToken))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"canonical reply"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2,"totalTokenCount":6}}`); err != nil {
			t.Errorf("writing host model response error = %v", err)
		}
	}))
	t.Cleanup(hostSrv.Close)

	sock := filepath.Join(dir, "a2a.sock")
	ready := startBinaryWithIO(t, bin, hostToken+"\n", nil,
		"--sandbox", serve.SandboxBwrap, "--command", fakeACP,
		"--workspace", serve.WorkspaceMemory, "--listen", "unix://"+sock,
		"--egress", "allowlist",
		"--model-endpoint", hostSrv.URL+"/model",
	)
	if ready.Egress != serve.EgressPolicy || ready.Sandbox != serve.SandboxBwrap {
		t.Fatalf("ready line = %+v, want egress %q in sandbox %q", ready, serve.EgressPolicy, serve.SandboxBwrap)
	}
	c, err := a2aclient.NewFromEndpoints(context.Background(), []*a2a.AgentInterface{a2a.NewAgentInterface("http://a2a/", a2a.TransportProtocolJSONRPC)}, a2aclient.WithJSONRPCTransport(unixClient(sock)))
	if err != nil {
		t.Fatalf("a2aclient.NewFromEndpoints() error = %v", err)
	}

	gemTask := sendTask(t, c, "ctx-model", `post https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:generateContent {"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	antTask := sendTask(t, c, "ctx-model", `post https://api.anthropic.com/v1/messages {"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	gemKey := sendTask(t, c, "ctx-model", "env GEMINI_API_KEY")
	antKey := sendTask(t, c, "ctx-model", "env ANTHROPIC_API_KEY")
	refused := sendTask(t, c, "ctx-model", "fetch https://blocked.test/")

	if got := testutil.AllArtifactText(gemTask); !strings.HasPrefix(got, "post 200 ") || !strings.Contains(got, `"canonical reply"`) {
		t.Fatalf("Gemini POST through --model-endpoint = %q, want 200 with canonical reply", got)
	}
	if got := testutil.AllArtifactText(antTask); !strings.HasPrefix(got, "post 200 ") || !strings.Contains(got, `"type":"message"`) || !strings.Contains(got, `"canonical reply"`) {
		t.Fatalf("Anthropic POST through --model-endpoint = %q, want 200 Anthropic message with canonical reply", got)
	}
	if got := testutil.AllArtifactText(gemKey); !strings.Contains(got, "AIza") {
		t.Fatalf("env GEMINI_API_KEY = %q, want a placeholder key", got)
	}
	if got := testutil.AllArtifactText(antKey); !strings.Contains(got, "sk-ant-api03-") {
		t.Fatalf("env ANTHROPIC_API_KEY = %q, want a placeholder key", got)
	}
	if got := testutil.AllArtifactText(refused); !strings.HasPrefix(got, "fetch error:") {
		t.Fatalf("fetch of refused host = %q, want an error", got)
	}

	mu.Lock()
	gotSeen := append([]string(nil), seen...)
	mu.Unlock()
	wantSeen := []string{
		"gemini:gemini-2.5-flash:ctx-model:" + string(gemTask.ID) + ":" + hostToken,
		"anthropic:claude-sonnet-4-5:ctx-model:" + string(antTask.ID) + ":" + hostToken,
	}
	if diff := cmp.Diff(wantSeen, gotSeen); diff != "" {
		t.Fatalf("host model endpoint calls wrong result (-want +got) diff = %s", diff)
	}
}
