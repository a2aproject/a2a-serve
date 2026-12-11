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

package serve

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/core/egress"
	"github.com/a2aproject/a2a-serve/core/sandbox"
	"github.com/a2aproject/a2a-serve/internal/sidecar/hosttools"
)

func TestCheckBoundaryRefusesFlagsThatNeedTheBoundary(t *testing.T) {
	t.Parallel()
	noBoundary := sandbox.Capabilities{Problem: "the relay image is missing"}
	tests := []struct {
		name string
		set  settings
		caps sandbox.Capabilities
		want string
	}{
		{name: "internet egress", set: settings{sandbox: SandboxDocker, policy: egress.Policy{Mode: egress.ModeInternet}}, caps: noBoundary},
		{name: "allowlist with a boundary", set: settings{sandbox: SandboxDocker, policy: egress.Policy{Mode: egress.ModeAllowlist}}, caps: sandbox.Capabilities{Boundary: true}},
		{name: "gvisor", set: settings{sandbox: SandboxGVisor}, caps: noBoundary, want: "--sandbox gvisor routes every connection"},
		{name: "egress proxy", set: settings{sandbox: SandboxDocker, egressProxy: "http://127.0.0.1:1"}, caps: noBoundary, want: "--egress-proxy needs a sandbox"},
		{name: "egress middleware", set: settings{sandbox: SandboxDocker, egressMiddleware: []egress.MiddlewareEntry{{Host: "api.test"}}}, caps: noBoundary, want: "--egress-middleware needs a sandbox"},
		{name: "model endpoint", set: settings{sandbox: SandboxDocker, modelEndpoint: "http://127.0.0.1:1"}, caps: noBoundary, want: "--model-endpoint needs a sandbox"},
		{name: "inject header", set: settings{sandbox: SandboxDocker, hasInjectHeaders: true}, caps: noBoundary, want: "--egress-inject-header needs a sandbox"},
		{name: "tools", set: settings{sandbox: SandboxDocker, tools: &hosttools.Endpoint{}}, caps: noBoundary, want: "--tools with --sandbox docker needs a sandbox"},
		{name: "allowlist", set: settings{sandbox: SandboxDocker, policy: egress.Policy{Mode: egress.ModeAllowlist}}, caps: noBoundary, want: "--egress allowlist needs a sandbox"},
		{name: "model key", set: settings{sandbox: SandboxDocker, hasModelKeys: true}, caps: noBoundary, want: "--inject-model-key needs a sandbox"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := checkBoundary(tc.set, tc.caps, "Docker here")

			if tc.want == "" {
				if err != nil {
					t.Fatalf("checkBoundary() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.caps.Problem) {
				t.Fatalf("checkBoundary() error = %v, want %q with the problem", err, tc.want)
			}
		})
	}
}

func TestResolveMakesTheDirectoriesAbsolute(t *testing.T) {
	t.Parallel()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Agent: "opencode", Sandbox: SandboxLocal, Workspace: "memory", Home: "home", StateDir: "./state/../state"}

	got, err := cfg.resolve(context.Background())
	if err != nil {
		t.Fatalf("Config.resolve() error = %v", err)
	}

	want := []string{filepath.Join(wd, "home"), filepath.Join(wd, "state")}
	if diff := cmp.Diff(want, []string{got.home, got.stateDir}); diff != "" {
		t.Fatalf("Config.resolve() directories wrong result (-want +got) diff = %s", diff)
	}
}
