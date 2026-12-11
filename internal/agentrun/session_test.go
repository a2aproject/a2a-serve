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

package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/core/sandbox"
	"github.com/a2aproject/a2a-serve/internal/agentprofile"
)

const githubMCP = `{"mcpServers":{"github":{"type":"http","url":"http://github.example/mcp"}}}`

// nopRuntime creates sandboxes that never start.
type nopRuntime struct{}

func (nopRuntime) Probe(context.Context) (sandbox.Capabilities, error) {
	return sandbox.Capabilities{}, nil
}

func (nopRuntime) Create(context.Context, sandbox.Spec) (sandbox.Sandbox, error) {
	return nopSandbox{}, nil
}

func writeMCP(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte(githubMCP), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSessionPolicyGoesToTheFolderTheProcessMounts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		lockHome bool
		want     string
	}{
		{name: "own home", lockHome: false, want: "owner"},
		{name: "locked home", lockHome: true, want: "callers"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ws := t.TempDir()
			writeMCP(t, ws)
			env := Environment{Workspace: sharedDir(ws), Home: t.TempDir(), Pool: "users", Process: &ProcessOptions{LockHome: tc.lockHome}}
			state := t.TempDir()
			r := newTestRunner(t, Config{
				Profile:  agentprofile.Claude(),
				StateDir: state,
				Callers:  fakeCallers{key: "user:anna", envs: map[string]Environment{"user:anna": env}},
				Pools:    map[string]Pool{"users": {}},
				Options:  Options{Mounts: []agentprofile.Mount{{Src: ws, Dst: ws}}},
			})

			if _, err := r.sessionParams(context.Background(), &a2asrv.ExecutorContext{ContextID: "c1"}); err != nil {
				t.Fatalf("Runner.sessionParams() error = %v", err)
			}

			data, err := os.ReadFile(filepath.Join(state, "policy", tc.want, "managed-settings.json"))
			if err != nil {
				t.Fatalf("os.ReadFile() error = %v", err)
			}
			var got struct {
				Permissions struct {
					Ask []string `json:"ask"`
				} `json:"permissions"`
			}
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("json.Unmarshal(%s) error = %v", data, err)
			}
			if !slices.Contains(got.Permissions.Ask, "mcp__github") {
				t.Fatalf("policy in %s asks before %v, want mcp__github", tc.want, got.Permissions.Ask)
			}
			other := map[string]string{"owner": "callers", "callers": "owner"}[tc.want]
			if _, err := os.Stat(filepath.Join(state, "policy", other)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("os.Stat(policy/%s) error = %v, want %v", other, err, os.ErrNotExist)
			}
		})
	}
}

func TestSessionGetsTheMCPServersOfTheWorkspaceOnTheHost(t *testing.T) {
	t.Parallel()
	host := t.TempDir()
	writeMCP(t, host)
	seen := filepath.Join(t.TempDir(), "workspace")
	workspace := func(context.Context, string, string) (Attachment, error) {
		return Attachment{Dir: host, Path: seen}, nil
	}
	env := Environment{Workspace: workspace, Name: "a2a-coder-anna", Home: t.TempDir(), Pool: "users"}
	r := newTestRunner(t, Config{
		Runtime: nopRuntime{},
		Callers: fakeCallers{key: "user:anna", envs: map[string]Environment{"user:anna": env}},
		Pools:   map[string]Pool{"users": {}},
	})
	p, err := r.prepare(context.Background(), io.Discard, io.Discard, "user:anna", env)
	if err != nil {
		t.Fatalf("Runner.prepare() error = %v", err)
	}
	t.Cleanup(func() {
		if err := p.stop(context.Background()); err != nil {
			t.Errorf("stopping the process error = %v", err)
		}
	})

	params, err := r.sessionParams(context.Background(), &a2asrv.ExecutorContext{ContextID: "c1"})
	if err != nil {
		t.Fatalf("Runner.sessionParams() error = %v", err)
	}

	if params.Cwd != seen {
		t.Fatalf("Runner.sessionParams() cwd = %q, want %q", params.Cwd, seen)
	}
	var got []string
	for _, raw := range params.MCPServers {
		var srv struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &srv); err != nil {
			t.Fatalf("json.Unmarshal(%s) error = %v", raw, err)
		}
		got = append(got, srv.Name)
	}
	if diff := cmp.Diff([]string{"github"}, got); diff != "" {
		t.Fatalf("Runner.sessionParams() MCP servers wrong result (-want +got) diff = %s", diff)
	}
	if names := r.ToolServers(); !slices.Contains(names, "github") {
		t.Fatalf("Runner.ToolServers() = %v, want github", names)
	}
}
