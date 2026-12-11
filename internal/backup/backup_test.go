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

package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agenterr"
)

const testScryptN = 1 << 10

func takeFast(ctx context.Context, d agentdir.Dir, dest Dest, cfg Config, now time.Time) (Snapshot, error) {
	return take(ctx, d, dest, cfg, now, testScryptN)
}

func restoreFast(ctx context.Context, dest Dest, name, key, root string, takeOver bool) ([]string, error) {
	return restore(ctx, dest, name, key, root, takeOver, testScryptN)
}

func encryptFast(t *testing.T, plain []byte, key string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := encryptWith(&buf, key, testScryptN)
	if err != nil {
		t.Fatalf("encryptWith() error = %v", err)
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	return buf.Bytes()
}

func decryptFast(enc []byte, key string) ([]byte, error) {
	r, err := decryptWith(bytes.NewReader(enc), key, testScryptN)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// newAgent creates an agent directory with a database, secrets, a harness
// home with a cache and a symlink, and a network identity.
func newAgent(t *testing.T) agentdir.Dir {
	t.Helper()
	return newAgentAt(t, t.TempDir())
}

func newAgentAt(t *testing.T, root string) agentdir.Dir {
	t.Helper()
	d, err := agentdir.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SaveConfig(&agentdir.Config{Name: "coder", Harness: "opencode"}); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveSecrets(agentdir.Secrets{"BACKUP_KEY": "k"}); err != nil {
		t.Fatal(err)
	}
	u := url.URL{Scheme: "file", OmitHost: true, Path: d.DBPath()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; CREATE TABLE notes (text TEXT); INSERT INTO notes VALUES ('remember me')`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("closing the database: %v", err)
		}
	})
	files := map[string]string{
		"recipe.lock":    "lock",
		"state/ads.json": "{}",
		"state/home/.config/opencode/opencode.json": "{}",
		"state/home/.cache/big":                     "cache",
		"state/home/.npm/pkg":                       "cache",
		"state/homes/u1/.claude/settings.json":      "{}",
		"state/homes/u1/.cache/big":                 "cache",
		"state/tsnet/tailscaled.state":              "identity",
		"state/agentmesh/node.key":                  "identity",
	}
	for p, content := range files {
		full := filepath.Join(d.Path(), p)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/src/app/.agents/skills/deploy", filepath.Join(d.Path(), "state/home/deploy")); err != nil {
		t.Fatal(err)
	}
	return d
}

// files lists the regular files and symlinks under root, with their
// contents or link targets.
func files(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if e.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			out[rel] = "-> " + target
			return err
		}
		if strings.HasSuffix(rel, ".db") || strings.HasSuffix(rel, "secrets") || strings.HasSuffix(rel, "config.yaml") {
			out[rel] = "present"
			return nil
		}
		data, err := os.ReadFile(p)
		out[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTakeAndRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src := newAgent(t)
	dest, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 2, 19, 35, 0, 0, time.UTC)
	snap, err := Take(ctx, src, dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, now)
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}
	if want := (Snapshot{Name: "coder-20261102T193500Z.a2abak", Agent: "coder", Taken: now}); snap != want {
		t.Fatalf("Take() = %+v, want %+v", snap, want)
	}

	tests := []struct {
		name     string
		takeOver bool
		want     map[string]string
	}{
		{
			name: "without the network identity",
			want: map[string]string{
				".gitignore":        "state/\n",
				"config.yaml":       "present",
				"recipe.lock":       "lock",
				"state/secrets":     "present",
				"state/server.db":   "present",
				"state/server.lock": "",
				"state/ads.json":    "{}",
				"state/home/.config/opencode/opencode.json": "{}",
				"state/home/deploy":                         "-> /src/app/.agents/skills/deploy",
				"state/homes/u1/.claude/settings.json":      "{}",
			},
		},
		{
			name:     "taking over",
			takeOver: true,
			want: map[string]string{
				".gitignore":        "state/\n",
				"config.yaml":       "present",
				"recipe.lock":       "lock",
				"state/secrets":     "present",
				"state/server.db":   "present",
				"state/server.lock": "",
				"state/ads.json":    "{}",
				"state/home/.config/opencode/opencode.json": "{}",
				"state/home/deploy":                         "-> /src/app/.agents/skills/deploy",
				"state/homes/u1/.claude/settings.json":      "{}",
				"state/tsnet/tailscaled.state":              "identity",
				"state/agentmesh/node.key":                  "identity",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if _, err := Restore(ctx, dest, snap.Name, "k", root, tc.takeOver); err != nil {
				t.Fatalf("Restore() error = %v", err)
			}
			d, err := agentdir.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, files(t, d.Path())); diff != "" {
				t.Fatalf("Restore() wrong files (-want +got) diff = %s", diff)
			}
			db, err := sql.Open("sqlite", d.DBPath())
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := db.Close(); err != nil {
					t.Errorf("closing the database: %v", err)
				}
			}()
			var text string
			if err := db.QueryRow(`SELECT text FROM notes`).Scan(&text); err != nil || text != "remember me" {
				t.Fatalf("restored database note = %q, %v, want %q", text, err, "remember me")
			}
			cfg, err := d.LoadConfig()
			if err != nil || cfg.Name != "coder" {
				t.Fatalf("restored config = %+v, %v, want coder", cfg, err)
			}
			secrets, err := d.LoadSecrets()
			if err != nil || secrets["BACKUP_KEY"] != "k" {
				t.Fatalf("restored secrets = %v, %v, want BACKUP_KEY", secrets, err)
			}
		})
	}
}

func TestRestoreErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dest, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := takeFast(ctx, newAgent(t), dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}

	empty := t.TempDir()
	if _, err := restoreFast(ctx, dest, snap.Name, "wrong", empty, false); err == nil {
		t.Fatalf("Restore() with the wrong key error = nil, want error")
	}
	if _, err := os.Stat(filepath.Join(empty, agentdir.Name)); !os.IsNotExist(err) {
		t.Fatalf("Restore() with the wrong key left %s: %v", agentdir.Name, err)
	}
	existing := newAgent(t)
	if _, err := restoreFast(ctx, dest, snap.Name, "k", existing.Root, false); err == nil || !strings.Contains(err.Error(), "already has an agent") {
		t.Fatalf("Restore() into an existing agent error = %v, want it refused", err)
	}
	other := filepath.Join(t.TempDir(), agentdir.Name)
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, other, map[string]string{"relay.yaml": "name: mesh"})
	if _, err := restoreFast(ctx, dest, snap.Name, "k", filepath.Dir(other), false); err == nil {
		t.Fatalf("Restore() into a non-empty %s error = nil, want error", agentdir.Name)
	}
	if diff := cmp.Diff(map[string]string{"relay.yaml": "name: mesh"}, files(t, other)); diff != "" {
		t.Fatalf("Restore() into a non-empty %s changed it (-want +got) diff = %s", agentdir.Name, diff)
	}
	withLock := filepath.Join(t.TempDir(), agentdir.Name)
	if err := os.Mkdir(withLock, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, withLock, map[string]string{"recipe.lock": "lock", "notes.txt": "mine"})
	if _, err := restoreFast(ctx, dest, snap.Name, "k", filepath.Dir(withLock), false); err == nil || !strings.Contains(err.Error(), "holds files other than config.yaml, recipe.lock and .gitignore") {
		t.Fatalf("Restore() into %s with recipe.lock and another file error = %v, want it refused", agentdir.Name, err)
	}
	if diff := cmp.Diff(map[string]string{"recipe.lock": "lock", "notes.txt": "mine"}, files(t, withLock)); diff != "" {
		t.Fatalf("Restore() into %s with recipe.lock and another file changed it (-want +got) diff = %s", agentdir.Name, diff)
	}
}

func TestRestoreKeepsCommittedFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dest, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	src := newAgent(t)
	snap, err := takeFast(ctx, src, dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}
	snapConfig, err := os.ReadFile(src.ConfigPath())
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		committed map[string]string
		want      map[string]string
		wantNotes []string
	}{
		{
			name:      "same recipe.lock",
			committed: map[string]string{"recipe.lock": "lock"},
			want:      map[string]string{"recipe.lock": "lock", ".gitignore": "state/\n"},
		},
		{
			name:      "recipe.lock of another commit",
			committed: map[string]string{"recipe.lock": "committed lock"},
			want:      map[string]string{"recipe.lock": "committed lock", ".gitignore": "state/\n"},
			wantNotes: []string{"a2a-serve recipe"},
		},
		{
			name:      "recipe.lock and .gitignore",
			committed: map[string]string{"recipe.lock": "lock", ".gitignore": "state/\n*.recipe\n"},
			want:      map[string]string{"recipe.lock": "lock", ".gitignore": "state/\n*.recipe\n"},
		},
		{
			name:      "same config.yaml",
			committed: map[string]string{"config.yaml": string(snapConfig), "recipe.lock": "lock", ".gitignore": "state/\n"},
			want:      map[string]string{"recipe.lock": "lock", ".gitignore": "state/\n"},
		},
		{
			name:      "config.yaml of another commit",
			committed: map[string]string{"config.yaml": "name: coder\nharness: claude\n", ".gitignore": "state/\n"},
			want:      map[string]string{"recipe.lock": "lock", ".gitignore": "state/\n"},
			wantNotes: []string{"replaced .a2a/config.yaml with the snapshot's"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			d, err := agentdir.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(d.Path(), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFiles(t, d.Path(), tc.committed)

			notes, err := restoreFast(ctx, dest, snap.Name, "k", root, false)
			if err != nil {
				t.Fatalf("Restore() error = %v", err)
			}

			if len(notes) != len(tc.wantNotes) {
				t.Fatalf("Restore() notes = %q, want notes containing %q", notes, tc.wantNotes)
			}
			for i, want := range tc.wantNotes {
				if !strings.Contains(notes[i], want) {
					t.Fatalf("Restore() notes = %q, want notes containing %q", notes, tc.wantNotes)
				}
			}
			got := files(t, d.Path())
			for name := range got {
				if _, ok := tc.want[name]; !ok {
					delete(got, name)
				}
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("Restore() wrong committed files (-want +got) diff = %s", diff)
			}
			gotConfig, err := os.ReadFile(d.ConfigPath())
			if err != nil {
				t.Fatalf("Restore() didn't restore the agent: %v", err)
			}
			if diff := cmp.Diff(string(snapConfig), string(gotConfig)); diff != "" {
				t.Fatalf("Restore() wrong config.yaml (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestRestoreConfigNoteNamesGitDiffOfTrackedConfig(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	ctx := context.Background()
	dest, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := takeFast(ctx, newAgent(t), dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}
	gitEnv := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_PAGER=cat")
	git := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = gitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v error = %v: %s", args, err, out)
		}
	}

	tests := []struct {
		name     string
		commit   bool
		wantHint bool
	}{
		{name: "committed config.yaml", commit: true, wantHint: true},
		{name: "untracked config.yaml", commit: false, wantHint: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(t.TempDir(), "my app")
			if err := os.MkdirAll(filepath.Join(root, agentdir.Name), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFiles(t, filepath.Join(root, agentdir.Name), map[string]string{"config.yaml": "name: coder\nharness: claude\n", ".gitignore": "state/\n"})
			git(t, root, "init", "-q")
			if tc.commit {
				git(t, root, "add", "-A")
				git(t, root, "commit", "-q", "-m", "agent")
			}

			notes, err := restoreFast(ctx, dest, snap.Name, "k", root, false)
			if err != nil {
				t.Fatalf("Restore() error = %v", err)
			}

			if len(notes) != 1 {
				t.Fatalf("Restore() notes = %q, want one note about config.yaml", notes)
			}
			_, rest, gotHint := strings.Cut(notes[0], "`")
			if gotHint != tc.wantHint {
				t.Fatalf("Restore() notes = %q, want a command in it: %v", notes, tc.wantHint)
			}
			if !gotHint {
				return
			}
			command, _, _ := strings.Cut(rest, "`")
			cmd := exec.Command("sh", "-c", command)
			cmd.Dir = t.TempDir()
			cmd.Env = gitEnv
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("running the note's command %q error = %v: %s", command, err, out)
			}
			if !strings.Contains(string(out), "-harness: claude") {
				t.Fatalf("the note's command %q = %s, want the diff of config.yaml", command, out)
			}
		})
	}
}

func TestRestoreIgnoresUnknownEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	destDir := t.TempDir()
	dest, err := Open(destDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := takeFast(ctx, newAgent(t), dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(destDir, snap.Name))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := decryptFast(data, "k")
	if err != nil {
		t.Fatal(err)
	}
	newer := "coder-20991231T000000Z" + Ext
	extra := map[string]string{"future.json": "{}", "state/future/data": "x"}
	if err := os.WriteFile(filepath.Join(destDir, newer), encryptFast(t, withEntries(t, plain, extra), "k"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()

	if _, err := restoreFast(ctx, dest, newer, "k", root, false); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}

	d, err := agentdir.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got := files(t, d.Path())
	for name := range extra {
		if _, ok := got[name]; ok {
			t.Fatalf("Restore() restored the unknown entry %s", name)
		}
	}
	if got["config.yaml"] != "present" {
		t.Fatalf("Restore() files = %v, want the agent restored", got)
	}
}

// withEntries returns the gzipped tar archive plain with the files extra
// added.
func withEntries(t *testing.T, plain []byte, extra map[string]string) []byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(tw, tr); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range extra {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRestoreFailureRemovesOnlyCreatedDirectories(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dest, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := takeFast(ctx, newAgent(t), dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}

	tests := []struct {
		name  string
		setup map[string]string
		root  string
		want  []string
	}{
		{name: "new directories", root: "new/app"},
		{name: "existing parent", setup: map[string]string{"new/": ""}, root: "new/app", want: []string{"new"}},
		{
			name:  "existing directory with a file",
			setup: map[string]string{"app/README.md": "readme"},
			root:  "app",
			want:  []string{"app", "app/README.md"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			for p, content := range tc.setup {
				full := filepath.Join(base, p)
				if strings.HasSuffix(p, "/") {
					if err := os.MkdirAll(full, 0o700); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if _, err := restoreFast(ctx, dest, snap.Name, "wrong", filepath.Join(base, tc.root), false); err == nil {
				t.Fatalf("Restore() with the wrong key error = nil, want error")
			}
			if diff := cmp.Diff(tc.want, paths(t, base)); diff != "" {
				t.Fatalf("Restore() with the wrong key wrong leftovers (-want +got) diff = %s", diff)
			}
		})
	}
}

// paths lists the files and directories under root.
func paths(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		rel, err := filepath.Rel(root, p)
		out = append(out, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRestoreRemovesLeftoverRestores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dest, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := takeFast(ctx, newAgent(t), dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}
	root := t.TempDir()
	d, err := agentdir.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(root, agentdir.Name+".restore-1")
	if err := os.MkdirAll(filepath.Join(leftover, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, leftover, map[string]string{"state/secrets": "plaintext"})
	running := filepath.Join(root, agentdir.Name+".restore-2")
	release, err := lockRestored(d, running)
	if err != nil {
		t.Fatalf("lockRestored() error = %v", err)
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Errorf("release() error = %v", err)
		}
	})

	if _, err := restoreFast(ctx, dest, snap.Name, "k", root, false); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}

	got, err := filepath.Glob(filepath.Join(root, agentdir.Name+".restore-*"))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{running}, got); diff != "" {
		t.Fatalf("Restore() wrong leftovers (-want +got) diff = %s", diff)
	}
}

func TestRestoreLeavesNoPartialAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src := newAgent(t)
	blob := make([]byte, 256<<10)
	if _, err := rand.Read(blob); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src.HomeDir(), "blob"), blob, 0o600); err != nil {
		t.Fatal(err)
	}
	destDir := t.TempDir()
	dest, err := Open(destDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := takeFast(ctx, src, dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(destDir, snap.Name))
	if err != nil {
		t.Fatal(err)
	}
	damaged := "damaged" + Ext
	if err := os.WriteFile(filepath.Join(destDir, damaged), data[:len(data)-100], 0o600); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	tests := []struct {
		name     string
		ctx      context.Context
		snapshot string
		emptyDir bool
	}{
		{name: "damaged snapshot", ctx: ctx, snapshot: damaged},
		{name: "damaged snapshot into an empty directory", ctx: ctx, snapshot: damaged, emptyDir: true},
		{name: "canceled", ctx: canceled, snapshot: snap.Name},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			d, err := agentdir.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			if tc.emptyDir {
				if err := os.Mkdir(d.Path(), 0o700); err != nil {
					t.Fatal(err)
				}
				want = []string{d.Path()}
			}

			if _, err := restoreFast(tc.ctx, dest, tc.snapshot, "k", root, false); err == nil {
				t.Fatalf("Restore() error = nil, want error")
			}
			got, err := filepath.Glob(filepath.Join(root, agentdir.Name+"*"))
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Fatalf("Restore() wrong leftovers (-want +got) diff = %s", diff)
			}
			if tc.emptyDir {
				if diff := cmp.Diff(map[string]string{}, files(t, d.Path())); diff != "" {
					t.Fatalf("Restore() wrote into %s (-want +got) diff = %s", agentdir.Name, diff)
				}
			}
			if _, err := restoreFast(ctx, dest, snap.Name, "k", root, false); err != nil {
				t.Fatalf("Restore() after a failed restore error = %v", err)
			}
		})
	}
}

func TestPrune(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	dest, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	for _, name := range []string{
		"coder-20261101T120000Z.a2abak",
		"coder-20261105T120000Z.a2abak",
		"coder-20261109T120000Z.a2abak",
		"other-20261101T120000Z.a2abak",
		"notes.txt",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Prune(ctx, dest, "coder", now, 7*24*time.Hour); err != nil {
		t.Fatalf("Prune() error = %v", err)
	}
	if err := Prune(ctx, dest, "other", now, 24*time.Hour); err != nil {
		t.Fatalf("Prune() error = %v", err)
	}
	names, err := dest.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"coder-20261105T120000Z.a2abak", "coder-20261109T120000Z.a2abak", "notes.txt", "other-20261101T120000Z.a2abak"}
	if diff := cmp.Diff(want, names); diff != "" {
		t.Fatalf("Prune() kept wrong snapshots (-want +got) diff = %s", diff)
	}
	latest, err := Latest(ctx, dest)
	if err != nil || latest.Name != "coder-20261109T120000Z.a2abak" {
		t.Fatalf("Latest() = %+v, %v, want the newest snapshot", latest, err)
	}
}

// undeletableDest stores and lists snapshots but refuses to delete them,
// like a bucket the credentials can only write to.
type undeletableDest struct{ Dest }

func (undeletableDest) Delete(_ context.Context, name string) error {
	return errors.New("AccessDeniedException: no storage.objects.delete access to " + name)
}

func TestTakeReportsFailedRetention(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	inner, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	for _, name := range []string{"coder-20261101T120000Z.a2abak", "coder-20261102T120000Z.a2abak"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dest := undeletableDest{inner}

	snap, err := takeFast(ctx, newAgent(t), dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, now)

	var retention *RetentionError
	if !errors.As(err, &retention) {
		t.Fatalf("Take() error = %v, want a *RetentionError", err)
	}
	want := Snapshot{Name: "coder-20261110T120000Z.a2abak", Agent: "coder", Taken: now}
	if diff := cmp.Diff(want, snap); diff != "" {
		t.Fatalf("Take() snapshot wrong result (-want +got) diff = %s", diff)
	}
	if diff := cmp.Diff(want, retention.Snapshot); diff != "" {
		t.Fatalf("Take() RetentionError.Snapshot wrong result (-want +got) diff = %s", diff)
	}
	if got := err.Error(); !strings.Contains(got, want.Name) || !strings.Contains(got, "AccessDeniedException") || !strings.Contains(got, "(and 1 more)") || strings.Contains(got, "\n") {
		t.Fatalf("Take() error = %q, want one line with the snapshot, the first delete failure and the count of the others", got)
	}
	if got := agenterr.HintText(err); !strings.Contains(got, "permission to delete") {
		t.Fatalf("Take() error hint = %q, want it to name the delete permission", got)
	}
	snaps, err := List(ctx, inner, "coder")
	if err != nil || len(snaps) != 3 {
		t.Fatalf("List() = %v, %v, want the new snapshot and the two old ones", snaps, err)
	}
}

// stallingDest serves the first n bytes of each snapshot, then closes
// stalled and blocks until the read context ends.
type stallingDest struct {
	Dest
	n       int
	stalled chan struct{}
}

func (s stallingDest) Get(ctx context.Context, name string) (io.ReadCloser, error) {
	rc, err := s.Dest.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	return &stallingReader{r: io.LimitReader(rc, int64(s.n)), c: rc, ctx: ctx, stalled: s.stalled}, nil
}

type stallingReader struct {
	r       io.Reader
	c       io.Closer
	ctx     context.Context
	stalled chan struct{}
}

func (r *stallingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if !errors.Is(err, io.EOF) {
		return n, err
	}
	close(r.stalled)
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func (r *stallingReader) Close() error { return r.c.Close() }

func TestRestoreDirIsIgnoredByGitWhileExtracting(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inner, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := takeFast(ctx, newAgent(t), inner, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}
	dest := stallingDest{Dest: inner, n: 1000, stalled: make(chan struct{})}
	root := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := restoreFast(ctx, dest, snap.Name, "k", root, false)
		done <- err
	}()

	<-dest.stalled
	dirs, err := filepath.Glob(filepath.Join(root, agentdir.RestorePrefix+"*"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("restore directories = %v, %v, want one", dirs, err)
	}
	got, err := os.ReadFile(filepath.Join(dirs[0], ".gitignore"))
	cancel()
	if err != nil || string(got) != "*\n" {
		t.Fatalf("restore directory .gitignore = %q, %v, want %q", got, err, "*\n")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Restore() error = %v, want %v", err, context.Canceled)
	}
}

func TestPruneRemovesOldPartialSnapshots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	dest, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	files := map[string]time.Time{
		"coder-20261110T110000Z.a2abak":           now.Add(-time.Hour),
		".tmp-coder-20261108T120000Z.a2abak123":   now.Add(-48 * time.Hour),
		".tmp-coder-20261110T110000Z.a2abak456":   now.Add(-time.Hour),
		".tmp-coder-x-20261108T120000Z.a2abak789": now.Add(-48 * time.Hour),
	}
	for name, mtime := range files {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	if err := Prune(ctx, dest, "coder", now, 7*24*time.Hour); err != nil {
		t.Fatalf("Prune() error = %v", err)
	}

	names, err := dest.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".tmp-coder-20261110T110000Z.a2abak456", ".tmp-coder-x-20261108T120000Z.a2abak789", "coder-20261110T110000Z.a2abak"}
	if diff := cmp.Diff(want, names); diff != "" {
		t.Fatalf("Prune() kept wrong files (-want +got) diff = %s", diff)
	}
}

func TestRestoreRefusesSymlinkedAgentDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dest, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := takeFast(ctx, newAgent(t), dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}
	other := filepath.Join(t.TempDir(), agentdir.Name)
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, other, map[string]string{"recipe.lock": "other"})
	root := t.TempDir()
	if err := os.Symlink(other, filepath.Join(root, agentdir.Name)); err != nil {
		t.Fatal(err)
	}

	if _, err := restoreFast(ctx, dest, snap.Name, "k", root, false); err == nil || !strings.Contains(err.Error(), "is a symlink") {
		t.Fatalf("Restore() into a symlinked %s error = %v, want it refused", agentdir.Name, err)
	}

	if diff := cmp.Diff(map[string]string{"recipe.lock": "other"}, files(t, other)); diff != "" {
		t.Fatalf("Restore() changed the symlinked agent directory (-want +got) diff = %s", diff)
	}
}

func TestRestoreLeavesSymlinkedLeftovers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dest, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := takeFast(ctx, newAgent(t), dest, Config{Agent: "coder", Key: "k", Retention: time.Hour}, time.Now())
	if err != nil {
		t.Fatalf("Take() error = %v", err)
	}
	victim := t.TempDir()
	writeFiles(t, victim, map[string]string{"notes.txt": "mine"})
	root := t.TempDir()
	d, err := agentdir.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, agentdir.Name+".restore-x")); err != nil {
		t.Fatal(err)
	}

	leftovers, err := LeftoverRestores(d)
	if err != nil {
		t.Fatalf("LeftoverRestores() error = %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("LeftoverRestores() = %v, want none", leftovers)
	}
	if _, err := restoreFast(ctx, dest, snap.Name, "k", root, false); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}

	if diff := cmp.Diff(map[string]string{"notes.txt": "mine"}, files(t, victim)); diff != "" {
		t.Fatalf("Restore() changed the target of a symlinked leftover (-want +got) diff = %s", diff)
	}
}
