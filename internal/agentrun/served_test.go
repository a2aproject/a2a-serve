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
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-serve/core/fsys"
	"github.com/a2aproject/a2a-serve/core/sandbox"
	"github.com/a2aproject/a2a-serve/internal/agentprofile"
)

// servedWritingRuntime creates sandboxes that write path into the served
// tree of their workspace as they are created.
type servedWritingRuntime struct{ path string }

func (servedWritingRuntime) Probe(context.Context) (sandbox.Capabilities, error) {
	return sandbox.Capabilities{Mounts: []sandbox.MountKind{sandbox.MountHostDir, sandbox.MountServed}}, nil
}

func (r servedWritingRuntime) Create(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	for _, m := range spec.Mounts {
		if m.Src.Kind() != sandbox.MountServed {
			continue
		}
		if _, err := m.Src.Tree().Write(ctx, r.path, strings.NewReader("x"), 0o644, ""); err != nil {
			return nil, err
		}
		return nopSandbox{}, nil
	}
	return nil, errors.New("no served mount")
}

func TestServedPrivateDirsOnDiskGoWithTheProcess(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	tree := fsys.Memory()
	env := Environment{
		Workspace: func(context.Context, string, string) (Attachment, error) {
			return Attachment{Dir: t.TempDir(), Path: "/workspace", Served: tree, PrivateOnDisk: true, Release: func() error { return nil }}, nil
		},
		Name: "a2a-coder",
		Home: t.TempDir(),
	}
	r := newTestRunner(t, Config{
		Profile:  agentprofile.Opencode(),
		Runtime:  servedWritingRuntime{path: ".opencode/node_modules/x.js"},
		StateDir: stateDir,
	})
	p, err := r.prepare(context.Background(), io.Discard, io.Discard, "", env)
	if err != nil {
		t.Fatalf("Runner.prepare() error = %v", err)
	}
	privateRoot := filepath.Join(stateDir, "run", "private")
	matches, err := filepath.Glob(filepath.Join(privateRoot, "*", ".opencode", "node_modules", "x.js"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the private folders on disk = %v, %v, want the file the agent wrote", matches, err)
	}
	if _, err := tree.Stat(context.Background(), ".opencode/node_modules/x.js"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the workspace's .opencode/node_modules/x.js error = %v, want %v", err, fs.ErrNotExist)
	}

	if err := p.stop(context.Background()); err != nil {
		t.Fatalf("stopping the process error = %v", err)
	}

	entries, err := os.ReadDir(privateRoot)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the private folders after the process stopped = %v, %v, want none", entries, err)
	}
}
