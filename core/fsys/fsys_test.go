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

package fsys_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/a2aproject/a2a-serve/core/fsys"
)

// impls are the trees under test, each with a feed of maxChanges changes.
var impls = map[string]func(t *testing.T, maxChanges int) fsys.FS{
	"memory": func(t *testing.T, maxChanges int) fsys.FS { return fsys.NewMemory(maxChanges) },
	"dir": func(t *testing.T, maxChanges int) fsys.FS {
		return fsys.NewDir(t.TempDir(), maxChanges, 1000, 20*time.Millisecond)
	},
	"client of memory over http": func(t *testing.T, maxChanges int) fsys.FS {
		return serveHTTP(t, fsys.NewMemory(maxChanges))
	},
	"client of dir over unix": func(t *testing.T, maxChanges int) fsys.FS {
		return serveUnix(t, fsys.NewDir(t.TempDir(), maxChanges, 1000, 20*time.Millisecond))
	},
}

// forEach runs test against every tree.
func forEach(t *testing.T, test func(t *testing.T, newFS func(maxChanges int) fsys.FS)) {
	t.Helper()
	for name, newFS := range impls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, func(maxChanges int) fsys.FS { return newFS(t, maxChanges) })
		})
	}
}

func newTree(t *testing.T, newFS func(int) fsys.FS) fsys.FS {
	t.Helper()
	return newFS(100)
}

func write(t *testing.T, f fsys.FS, path, data string, mode fs.FileMode) fsys.Info {
	t.Helper()
	info, err := f.Write(context.Background(), path, strings.NewReader(data), mode, "")
	if err != nil {
		t.Fatalf("FS.Write(%q) error = %v", path, err)
	}
	return info
}

func read(t *testing.T, f fsys.FS, path string) string {
	t.Helper()
	rc, err := f.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("FS.Open(%q) error = %v", path, err)
	}
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("reading %q error = %v", path, err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("closing %q error = %v", path, err)
	}
	return string(data)
}

func stat(t *testing.T, f fsys.FS, path string) fsys.Info {
	t.Helper()
	info, err := f.Stat(context.Background(), path)
	if err != nil {
		t.Fatalf("FS.Stat(%q) error = %v", path, err)
	}
	return info
}

// entry is what the tests compare of an Info.
type entry struct {
	Path    string
	Mode    fs.FileMode
	Size    int64
	Target  string
	Removed bool
}

func entries(infos []fsys.Info) []entry {
	out := make([]entry, len(infos))
	for i, info := range infos {
		out[i] = entry{Path: info.Path, Mode: info.Mode, Size: info.Size, Target: info.Target, Removed: info.Removed}
	}
	return out
}

func TestWriteCreatesFileAndParents(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		info := write(t, f, "a/b/c.txt", "hello", 0o644)

		if diff := cmp.Diff(entry{Path: "a/b/c.txt", Mode: 0o644, Size: 5}, entries([]fsys.Info{info})[0]); diff != "" {
			t.Fatalf("FS.Write() wrong info (-want +got) diff = %s", diff)
		}
		if info.Version == "" {
			t.Fatalf("FS.Write() version = %q, want one", info.Version)
		}
		if got := read(t, f, "a/b/c.txt"); got != "hello" {
			t.Fatalf("FS.Open() content = %q, want %q", got, "hello")
		}
		got, err := f.ReadDir(context.Background(), "a")
		if err != nil {
			t.Fatalf("FS.ReadDir(a) error = %v", err)
		}
		if diff := cmp.Diff([]entry{{Path: "a/b", Mode: fs.ModeDir | 0o755}}, entries(got)); diff != "" {
			t.Fatalf("FS.ReadDir(a) wrong entries (-want +got) diff = %s", diff)
		}
		if !stat(t, f, ".").Mode.IsDir() {
			t.Fatalf("FS.Stat(.) isn't a directory")
		}
	})
}

func TestWriteKeepsMode(t *testing.T) {
	t.Parallel()
	modes := []fs.FileMode{0o644, 0o755, 0o600, 0o700}
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		for _, mode := range modes {
			path := "f-" + mode.String()
			write(t, f, path, "x", mode|fs.ModeSetuid)
			if got := stat(t, f, path).Mode; got != mode {
				t.Fatalf("FS.Stat(%q).Mode = %v, want %v", path, got, mode)
			}
		}
	})
}

func TestWriteChecksVersion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		setup     func(t *testing.T, f fsys.FS) (ifVersion string)
		path      string
		wantErr   error
		wantAfter string
	}{
		{name: "unconditional over a file", path: "f", setup: func(t *testing.T, f fsys.FS) string { write(t, f, "f", "old", 0o644); return "" }, wantAfter: "new"},
		{name: "matching version", path: "f", setup: func(t *testing.T, f fsys.FS) string { return write(t, f, "f", "old", 0o644).Version }, wantAfter: "new"},
		{
			name: "stale version",
			path: "f",
			setup: func(t *testing.T, f fsys.FS) string {
				v := write(t, f, "f", "old", 0o644).Version
				time.Sleep(10 * time.Millisecond)
				write(t, f, "f", "theirs", 0o644)
				return v
			},
			wantErr:   fsys.ErrConflict,
			wantAfter: "theirs",
		},
		{name: "version of a missing file", path: "f", setup: func(t *testing.T, f fsys.FS) string { return "1" }, wantErr: fsys.ErrConflict},
		{name: "only if missing, missing", path: "f", setup: func(t *testing.T, f fsys.FS) string { return fsys.IfMissing }, wantAfter: "new"},
		{
			name:      "only if missing, present",
			path:      "f",
			setup:     func(t *testing.T, f fsys.FS) string { write(t, f, "f", "theirs", 0o644); return fsys.IfMissing },
			wantErr:   fsys.ErrConflict,
			wantAfter: "theirs",
		},
	}
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				f := newTree(t, newFS)
				ifVersion := tc.setup(t, f)
				info, err := f.Write(context.Background(), tc.path, strings.NewReader("new"), 0o644, ifVersion)
				if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) {
					t.Fatalf("FS.Write() error = %v, want %v", err, tc.wantErr)
				}
				if err == nil && info.Version == ifVersion {
					t.Fatalf("FS.Write() version = %q, want a new one", info.Version)
				}
				if tc.wantAfter == "" {
					if _, err := f.Stat(context.Background(), tc.path); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("FS.Stat() after a refused write error = %v, want %v", err, fs.ErrNotExist)
					}
					return
				}
				if got := read(t, f, tc.path); got != tc.wantAfter {
					t.Fatalf("FS.Open() after the write = %q, want %q", got, tc.wantAfter)
				}
			})
		}
	})
}

func TestWriteRefusesDirectory(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		write(t, f, "d/f", "x", 0o644)
		if _, err := f.Write(context.Background(), "d", strings.NewReader("x"), 0o644, ""); err == nil {
			t.Fatalf("FS.Write() over a directory error = nil, want one")
		}
		if _, err := f.Write(context.Background(), "d/f/g", strings.NewReader("x"), 0o644, ""); err == nil {
			t.Fatalf("FS.Write() under a file error = nil, want one")
		}
	})
}

func TestStatUnderAFileDoesNotExist(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		write(t, f, "file", "x", 0o644)
		if _, err := f.Stat(context.Background(), "file/child"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("FS.Stat() under a file error = %v, want %v", err, fs.ErrNotExist)
		}
	})
}

func TestMkdir(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		ctx := context.Background()
		if err := f.Mkdir(ctx, "a/b", 0o700); err != nil {
			t.Fatalf("FS.Mkdir(a/b) error = %v", err)
		}
		if got := stat(t, f, "a/b").Mode; got != fs.ModeDir|0o700 {
			t.Fatalf("FS.Stat(a/b).Mode = %v, want %v", got, fs.ModeDir|0o700)
		}
		if got := stat(t, f, "a").Mode; !got.IsDir() {
			t.Fatalf("FS.Stat(a).Mode = %v, want a directory", got)
		}
		if err := f.Mkdir(ctx, "a/b", 0o755); err != nil {
			t.Fatalf("FS.Mkdir() of an existing directory error = %v, want nil", err)
		}
		write(t, f, "file", "x", 0o644)
		if err := f.Mkdir(ctx, "file", 0o755); !errors.Is(err, fs.ErrExist) {
			t.Fatalf("FS.Mkdir() over a file error = %v, want %v", err, fs.ErrExist)
		}
	})
}

func TestPathsDontGoThroughSymlinks(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		ctx := context.Background()
		write(t, f, "dir/secret", "secret", 0o644)
		if err := f.Symlink(ctx, "dir", "link"); err != nil {
			t.Fatalf("FS.Symlink() error = %v", err)
		}
		tests := []struct {
			name string
			op   func() error
			want error
		}{
			{name: "stat", op: func() error { _, err := f.Stat(ctx, "link/secret"); return err }, want: fs.ErrNotExist},
			{name: "open", op: func() error { _, err := f.Open(ctx, "link/secret"); return err }, want: fs.ErrNotExist},
			{name: "list the link", op: func() error { _, err := f.ReadDir(ctx, "link"); return err }, want: syscall.ENOTDIR},
			{name: "list through the link", op: func() error { _, err := f.ReadDir(ctx, "link/sub"); return err }, want: fs.ErrNotExist},
			{name: "remove", op: func() error { return f.Remove(ctx, "link/secret") }, want: fs.ErrNotExist},
			{name: "rename from", op: func() error { return f.Rename(ctx, "link/secret", "stolen") }, want: fs.ErrNotExist},
			{name: "write", op: func() error { _, err := f.Write(ctx, "link/new", strings.NewReader("x"), 0o644, ""); return err }, want: syscall.ENOTDIR},
			{name: "write deeper", op: func() error { _, err := f.Write(ctx, "link/a/new", strings.NewReader("x"), 0o644, ""); return err }, want: syscall.ENOTDIR},
			{name: "mkdir", op: func() error { return f.Mkdir(ctx, "link/new", 0o755) }, want: syscall.ENOTDIR},
			{name: "symlink", op: func() error { return f.Symlink(ctx, "x", "link/new") }, want: syscall.ENOTDIR},
			{name: "rename to", op: func() error { return f.Rename(ctx, "dir/secret", "link/moved") }, want: syscall.ENOTDIR},
		}
		for _, tc := range tests {
			if err := tc.op(); !errors.Is(err, tc.want) {
				t.Fatalf("%s through a symlink error = %v, want %v", tc.name, err, tc.want)
			}
		}
		got, err := f.ReadDir(ctx, "dir")
		if err != nil {
			t.Fatalf("FS.ReadDir(dir) error = %v", err)
		}
		if diff := cmp.Diff([]entry{{Path: "dir/secret", Mode: 0o644, Size: 6}}, entries(got)); diff != "" {
			t.Fatalf("FS.ReadDir(dir) after the operations through the symlink wrong entries (-want +got) diff = %s", diff)
		}
	})
}

func TestSymlink(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		ctx := context.Background()
		write(t, f, "target.txt", "hello", 0o644)
		if err := f.Symlink(ctx, "../target.txt", "links/rel"); err != nil {
			t.Fatalf("FS.Symlink() error = %v", err)
		}
		if err := f.Symlink(ctx, "/etc/passwd", "links/abs"); err != nil {
			t.Fatalf("FS.Symlink() with an absolute target error = %v", err)
		}
		got, err := f.ReadDir(ctx, "links")
		if err != nil {
			t.Fatalf("FS.ReadDir(links) error = %v", err)
		}
		want := []entry{{Path: "links/abs", Mode: fs.ModeSymlink | 0o777, Size: int64(len("/etc/passwd")), Target: "/etc/passwd"}, {Path: "links/rel", Mode: fs.ModeSymlink | 0o777, Size: int64(len("../target.txt")), Target: "../target.txt"}}
		if diff := cmp.Diff(want, entries(got), cmpopts.IgnoreFields(entry{}, "Size")); diff != "" {
			t.Fatalf("FS.ReadDir(links) wrong entries (-want +got) diff = %s", diff)
		}
		if _, err := f.Open(ctx, "links/abs"); err == nil {
			t.Fatalf("FS.Open() of a symlink error = nil, want one")
		}
		if err := f.Symlink(ctx, "x", "target.txt"); !errors.Is(err, fs.ErrExist) {
			t.Fatalf("FS.Symlink() over a file error = %v, want %v", err, fs.ErrExist)
		}
		if err := f.Symlink(ctx, "", "empty"); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("FS.Symlink() to an empty target error = %v, want %v", err, fs.ErrInvalid)
		}
	})
}

func TestRename(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		from, to string
		wantErr  bool
		want     map[string]string
		gone     []string
	}{
		{name: "file to a new directory", from: "a.txt", to: "new/b.txt", want: map[string]string{"new/b.txt": "a"}, gone: []string{"a.txt"}},
		{name: "file over a file", from: "a.txt", to: "dir/c.txt", want: map[string]string{"dir/c.txt": "a"}, gone: []string{"a.txt"}},
		{name: "directory with contents", from: "dir", to: "moved/dir", want: map[string]string{"moved/dir/c.txt": "c", "moved/dir/sub/d.txt": "d"}, gone: []string{"dir"}},
		{name: "directory over a directory", from: "dir", to: "empty", wantErr: true},
		{name: "directory over a file", from: "dir", to: "a.txt", wantErr: true},
		{name: "file over a directory", from: "a.txt", to: "dir", wantErr: true},
		{name: "directory into itself", from: "dir", to: "dir/sub/x", wantErr: true},
		{name: "missing", from: "missing", to: "x", wantErr: true},
		{name: "file to itself", from: "a.txt", to: "a.txt", want: map[string]string{"a.txt": "a"}},
		{name: "directory to itself", from: "dir", to: "dir", want: map[string]string{"dir/c.txt": "c"}},
	}
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				f := newTree(t, newFS)
				ctx := context.Background()
				write(t, f, "a.txt", "a", 0o644)
				write(t, f, "dir/c.txt", "c", 0o644)
				write(t, f, "dir/sub/d.txt", "d", 0o644)
				if err := f.Mkdir(ctx, "empty", 0o755); err != nil {
					t.Fatalf("FS.Mkdir() error = %v", err)
				}
				err := f.Rename(ctx, tc.from, tc.to)
				if (err != nil) != tc.wantErr {
					t.Fatalf("FS.Rename(%q, %q) error = %v, want error %v", tc.from, tc.to, err, tc.wantErr)
				}
				for path, data := range tc.want {
					if got := read(t, f, path); got != data {
						t.Fatalf("FS.Open(%q) after the rename = %q, want %q", path, got, data)
					}
				}
				for _, path := range tc.gone {
					if _, err := f.Stat(ctx, path); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("FS.Stat(%q) after the rename error = %v, want %v", path, err, fs.ErrNotExist)
					}
				}
			})
		}
	})
}

func TestRemove(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		ctx := context.Background()
		write(t, f, "dir/a/b.txt", "b", 0o644)
		write(t, f, "keep.txt", "k", 0o644)
		if err := f.Remove(ctx, "dir"); err != nil {
			t.Fatalf("FS.Remove(dir) error = %v", err)
		}
		if _, err := f.Stat(ctx, "dir/a/b.txt"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("FS.Stat() under a removed directory error = %v, want %v", err, fs.ErrNotExist)
		}
		got, err := f.ReadDir(ctx, ".")
		if err != nil {
			t.Fatalf("FS.ReadDir(.) error = %v", err)
		}
		if diff := cmp.Diff([]entry{{Path: "keep.txt", Mode: 0o644, Size: 1}}, entries(got)); diff != "" {
			t.Fatalf("FS.ReadDir(.) after the removal wrong entries (-want +got) diff = %s", diff)
		}
		if err := f.Remove(ctx, "dir"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("FS.Remove() of a missing path error = %v, want %v", err, fs.ErrNotExist)
		}
		if err := f.Remove(ctx, "."); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("FS.Remove(.) error = %v, want %v", err, fs.ErrInvalid)
		}
	})
}

func TestRefusesInvalidPaths(t *testing.T) {
	t.Parallel()
	paths := []string{"", "/etc/passwd", "..", "../x", "a/../../x", "a/../b", "./a", "a/", "a//b", "a\x00b"}
	ops := map[string]func(f fsys.FS, p string) error{
		"Stat":    func(f fsys.FS, p string) error { _, err := f.Stat(context.Background(), p); return err },
		"ReadDir": func(f fsys.FS, p string) error { _, err := f.ReadDir(context.Background(), p); return err },
		"Open":    func(f fsys.FS, p string) error { _, err := f.Open(context.Background(), p); return err },
		"Write": func(f fsys.FS, p string) error {
			_, err := f.Write(context.Background(), p, strings.NewReader("x"), 0o644, "")
			return err
		},
		"Mkdir":       func(f fsys.FS, p string) error { return f.Mkdir(context.Background(), p, 0o755) },
		"Symlink":     func(f fsys.FS, p string) error { return f.Symlink(context.Background(), "x", p) },
		"Rename from": func(f fsys.FS, p string) error { return f.Rename(context.Background(), p, "x") },
		"Rename to":   func(f fsys.FS, p string) error { return f.Rename(context.Background(), "ok", p) },
		"Remove":      func(f fsys.FS, p string) error { return f.Remove(context.Background(), p) },
	}
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		write(t, f, "ok", "x", 0o644)
		for name, op := range ops {
			for _, p := range paths {
				if err := op(f, p); !errors.Is(err, fs.ErrInvalid) {
					t.Fatalf("FS.%s(%q) error = %v, want %v", name, p, err, fs.ErrInvalid)
				}
			}
		}
	})
}

// changes returns the changes after cursor that are there now.
func changes(t *testing.T, f fsys.FS, cursor string) ([]fsys.Info, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	got, next, err := f.Changes(ctx, cursor)
	if err != nil {
		t.Fatalf("FS.Changes() error = %v", err)
	}
	return got, next
}

func TestChanges(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		ctx := context.Background()
		write(t, f, "old.txt", "old", 0o644)
		got, cursor := changes(t, f, "")
		if len(got) != 0 || cursor == "" {
			t.Fatalf("FS.Changes(\"\") = %v, %q, want no changes and a cursor", got, cursor)
		}

		file := write(t, f, "new.txt", "new", 0o755)
		if err := f.Mkdir(ctx, "dir", 0o755); err != nil {
			t.Fatalf("FS.Mkdir() error = %v", err)
		}
		got, cursor = changes(t, f, cursor)
		if diff := cmp.Diff([]entry{{Path: "dir", Mode: fs.ModeDir | 0o755}, {Path: "new.txt", Mode: 0o755, Size: 3}}, entries(got), cmpopts.SortSlices(func(a, b entry) bool { return a.Path < b.Path })); diff != "" {
			t.Fatalf("FS.Changes() wrong changes (-want +got) diff = %s", diff)
		}
		for _, c := range got {
			if c.Path == "new.txt" && c.Version != file.Version {
				t.Fatalf("FS.Changes() version of new.txt = %q, want the version of its write %q", c.Version, file.Version)
			}
		}

		if err := f.Remove(ctx, "old.txt"); err != nil {
			t.Fatalf("FS.Remove() error = %v", err)
		}
		got, cursor = changes(t, f, cursor)
		if diff := cmp.Diff([]entry{{Path: "old.txt", Removed: true}}, entries(got)); diff != "" {
			t.Fatalf("FS.Changes() after a removal wrong changes (-want +got) diff = %s", diff)
		}
		if got, _ := changes(t, f, cursor); len(got) != 0 {
			t.Fatalf("FS.Changes() with no change = %v, want none", got)
		}
	})
}

func TestChangesWaitsForChange(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		_, cursor := changes(t, f, "")
		type result struct {
			got []fsys.Info
			err error
		}
		done := make(chan result, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			got, _, err := f.Changes(ctx, cursor)
			done <- result{got, err}
		}()
		time.Sleep(50 * time.Millisecond)
		write(t, f, "late.txt", "x", 0o644)
		r := <-done
		if r.err != nil {
			t.Fatalf("FS.Changes() error = %v", r.err)
		}
		if diff := cmp.Diff([]entry{{Path: "late.txt", Mode: 0o644, Size: 1}}, entries(r.got)); diff != "" {
			t.Fatalf("FS.Changes() wrong changes (-want +got) diff = %s", diff)
		}
	})
}

func TestChangesEndsWithContext(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		_, cursor := changes(t, f, "")
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		got, next, err := f.Changes(ctx, cursor)
		if err != nil || len(got) != 0 || next != cursor {
			t.Fatalf("FS.Changes() past the deadline = %v, %q, %v, want no changes, %q, nil", got, next, err, cursor)
		}
		ctx, cancel = context.WithCancel(context.Background())
		cancel()
		if _, _, err := f.Changes(ctx, cursor); !errors.Is(err, context.Canceled) {
			t.Fatalf("FS.Changes() with a canceled context error = %v, want %v", err, context.Canceled)
		}
	})
}

func TestChangesAsksToResync(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newFS(2)
		_, start := changes(t, f, "")
		cursor := start
		for i := range 6 {
			write(t, f, "f"+string(rune('a'+i)), "x", 0o644)
			_, cursor = changes(t, f, cursor)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 0)
		defer cancel()
		_, next, err := f.Changes(ctx, start)
		if !errors.Is(err, fsys.ErrResync) {
			t.Fatalf("FS.Changes() of an old cursor error = %v, want %v", err, fsys.ErrResync)
		}
		if got, _ := changes(t, f, next); len(got) != 0 {
			t.Fatalf("FS.Changes() of the cursor of a resync = %v, want no changes", got)
		}
		for _, cursor := range []string{"garbage", "0.0"} {
			if _, _, err := f.Changes(ctx, cursor); !errors.Is(err, fsys.ErrResync) {
				t.Fatalf("FS.Changes(%q) error = %v, want %v", cursor, err, fsys.ErrResync)
			}
		}
		_, other := changes(t, newFS(2), "")
		if _, _, err := f.Changes(ctx, other); !errors.Is(err, fsys.ErrResync) {
			t.Fatalf("FS.Changes() with the cursor of another tree error = %v, want %v", err, fsys.ErrResync)
		}
	})
}

func TestDirSeesOutsideChanges(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	f := fsys.NewDir(root, 100, 1000, 20*time.Millisecond)
	_, cursor := changes(t, f, "")
	go func() {
		time.Sleep(50 * time.Millisecond)
		if err := os.WriteFile(filepath.Join(root, "outside.txt"), []byte("x"), 0o644); err != nil {
			t.Errorf("os.WriteFile() error = %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A scan may see the file between its creation and its write, and report
	// it empty first.
	var got []fsys.Info
	for {
		changed, next, err := f.Changes(ctx, cursor)
		if err != nil {
			t.Fatalf("FS.Changes() error = %v", err)
		}
		got, cursor = changed, next
		if len(got) != 1 || got[0].Size != 0 {
			break
		}
	}
	if diff := cmp.Diff([]entry{{Path: "outside.txt", Size: 1}}, entries(got), cmpopts.IgnoreFields(entry{}, "Mode")); diff != "" {
		t.Fatalf("FS.Changes() wrong changes (-want +got) diff = %s", diff)
	}
}

func TestDirChangesSurvivesDirectoriesRemovedWhileItLooks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	f := fsys.NewDir(root, 100, 100_000, time.Hour)
	_, cursor := changes(t, f, "")
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			for i := range 20 {
				if err := os.MkdirAll(filepath.Join(root, "a", strconv.Itoa(i), "b", "c"), 0o755); err != nil {
					t.Errorf("os.MkdirAll() error = %v", err)
					return
				}
			}
			if err := os.RemoveAll(filepath.Join(root, "a")); err != nil {
				t.Errorf("os.RemoveAll() error = %v", err)
				return
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		ctx, cancel := context.WithTimeout(context.Background(), 0)
		_, next, err := f.Changes(ctx, cursor)
		cancel()
		if err != nil {
			t.Fatalf("FS.Changes() while directories go error = %v", err)
		}
		cursor = next
	}
}

func TestDirStaysInRoot(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	f := fsys.Dir(root)
	ctx := context.Background()
	if _, err := f.Open(ctx, "out/secret"); err == nil {
		t.Fatalf("FS.Open() through a symlink out of the root error = nil, want one")
	}
	if _, err := f.Write(ctx, "out/new", strings.NewReader("x"), 0o644, ""); err == nil {
		t.Fatalf("FS.Write() through a symlink out of the root error = nil, want one")
	}
	if _, err := f.ReadDir(ctx, "out"); err == nil {
		t.Fatalf("FS.ReadDir() of a symlink error = nil, want one")
	}
	if err := f.Rename(ctx, "out/secret", "stolen"); err == nil {
		t.Fatalf("FS.Rename() through a symlink out of the root error = nil, want one")
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("os.Stat() of a file written out of the root error = %v, want %v", err, fs.ErrNotExist)
	}
	if got := stat(t, f, "out"); got.Target != outside || got.Mode&fs.ModeSymlink == 0 {
		t.Fatalf("FS.Stat(out) = %+v, want the symlink to %s", got, outside)
	}
}

func TestDirBoundsEntries(t *testing.T) {
	t.Parallel()
	f := fsys.NewDir(t.TempDir(), 100, 3, time.Second)
	for _, name := range []string{"a", "b", "c", "d"} {
		write(t, f, name, "x", 0o644)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	if _, _, err := f.Changes(ctx, ""); !errors.Is(err, fsys.ErrTooManyEntries) {
		t.Fatalf("FS.Changes() of a directory over the limit error = %v, want %v", err, fsys.ErrTooManyEntries)
	}
}

func TestMemoryWithLimitsRefusesGrowthPastThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name   string
		limits fsys.MemoryLimits
		grow   func(f fsys.FS) error
	}{
		{
			name:   "write past the bytes",
			limits: fsys.MemoryLimits{MaxBytes: 5, MaxEntries: 10},
			grow: func(f fsys.FS) error {
				_, err := f.Write(ctx, "b", strings.NewReader("123"), 0o644, "")
				return err
			},
		},
		{
			name:   "write past the entries",
			limits: fsys.MemoryLimits{MaxBytes: 100, MaxEntries: 3},
			grow: func(f fsys.FS) error {
				_, err := f.Write(ctx, "d/e/b", strings.NewReader("1"), 0o644, "")
				return err
			},
		},
		{
			name:   "mkdir past the entries",
			limits: fsys.MemoryLimits{MaxBytes: 100, MaxEntries: 2},
			grow:   func(f fsys.FS) error { return f.Mkdir(ctx, "d/e", 0o755) },
		},
		{
			name:   "symlink past the entries",
			limits: fsys.MemoryLimits{MaxBytes: 100, MaxEntries: 2},
			grow:   func(f fsys.FS) error { return f.Symlink(ctx, "a", "x/l") },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := fsys.MemoryWithLimits(tc.limits)
			write(t, f, "a", "123", 0o644)

			err := tc.grow(f)

			if !errors.Is(err, fsys.ErrFull) {
				t.Fatalf("growing the tree past its limits error = %v, want %v", err, fsys.ErrFull)
			}
			got, err := f.ReadDir(ctx, ".")
			if err != nil {
				t.Fatalf("FS.ReadDir() error = %v", err)
			}
			want := []entry{{Path: "a", Mode: 0o644, Size: 3}}
			if diff := cmp.Diff(want, entries(got)); diff != "" {
				t.Fatalf("FS.ReadDir() after the refused change wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestMemoryWithLimitsFreesWhatItRemoves(t *testing.T) {
	t.Parallel()
	f := fsys.MemoryWithLimits(fsys.MemoryLimits{MaxBytes: 4, MaxEntries: 3})
	write(t, f, "d/a", "1234", 0o644)
	write(t, f, "d/a", "4321", 0o644)
	if err := f.Remove(context.Background(), "d"); err != nil {
		t.Fatalf("FS.Remove() error = %v", err)
	}
	write(t, f, "x/y/b", "5678", 0o644)
}

// blockingReader returns its data, and then blocks until release closes.
type blockingReader struct {
	data    []byte
	read    chan struct{}
	release chan struct{}
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	close(r.read)
	<-r.release
	return 0, io.EOF
}

func TestMemoryWithLimitsBoundsWritesInFlight(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := fsys.MemoryWithLimits(fsys.MemoryLimits{MaxBytes: 4})
	slow := &blockingReader{data: []byte("123"), read: make(chan struct{}), release: make(chan struct{})}
	errs := make(chan error, 1)
	go func() {
		_, err := f.Write(ctx, "slow", slow, 0o644, "")
		errs <- err
	}()
	<-slow.read

	_, err := f.Write(ctx, "other", strings.NewReader("12"), 0o644, "")

	close(slow.release)
	if !errors.Is(err, fsys.ErrFull) {
		t.Fatalf("FS.Write() while another write holds most of the bytes error = %v, want %v", err, fsys.ErrFull)
	}
	if err := <-errs; err != nil {
		t.Fatalf("FS.Write(slow) error = %v", err)
	}
}

// readsCounter counts the reads of a reader.
type readsCounter struct {
	io.Reader
	reads int
}

func (r *readsCounter) Read(p []byte) (int, error) {
	r.reads++
	return r.Reader.Read(p)
}

func TestMemoryChecksVersionBeforeReading(t *testing.T) {
	t.Parallel()
	f := fsys.MemoryWithLimits(fsys.MemoryLimits{MaxBytes: 100})
	write(t, f, "a", "1", 0o644)
	r := &readsCounter{Reader: strings.NewReader("2")}
	if _, err := f.Write(context.Background(), "a", r, 0o644, fsys.IfMissing); !errors.Is(err, fsys.ErrConflict) {
		t.Fatalf("FS.Write() with a stale version error = %v, want %v", err, fsys.ErrConflict)
	}
	if r.reads != 0 {
		t.Fatalf("FS.Write() with a stale version read the body %d times, want 0", r.reads)
	}
}

func TestMemoryWithLimitsCountsReplacedFilesThatGo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := map[string]func(f fsys.FS) error{
		"removed": func(f fsys.FS) error { return f.Remove(ctx, "a") },
		"renamed": func(f fsys.FS) error {
			if err := f.Rename(ctx, "a", "b"); err != nil {
				return err
			}
			return f.Remove(ctx, "b")
		},
	}
	for name, drop := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := fsys.MemoryWithLimits(fsys.MemoryLimits{MaxBytes: 4})
			write(t, f, "a", "1234", 0o644)
			slow := &blockingReader{data: []byte("1234"), read: make(chan struct{}), release: make(chan struct{})}
			errs := make(chan error, 1)
			go func() {
				_, err := f.Write(ctx, "a", slow, 0o644, "")
				errs <- err
			}()
			<-slow.read
			if err := drop(f); err != nil {
				t.Fatalf("dropping a error = %v", err)
			}

			_, err := f.Write(ctx, "c", strings.NewReader("1"), 0o644, "")

			close(slow.release)
			if !errors.Is(err, fsys.ErrFull) {
				t.Fatalf("FS.Write() while a stalled overwrite of a file that went holds its bytes error = %v, want %v", err, fsys.ErrFull)
			}
			if err := <-errs; err != nil {
				t.Fatalf("FS.Write() of the stalled overwrite error = %v", err)
			}
			write(t, f, "a", "4321", 0o644)
		})
	}
}

func TestTreesOpenRangesWithoutReadingWhatComesBefore(t *testing.T) {
	t.Parallel()
	trees := map[string]fsys.FS{
		"memory": fsys.Memory(),
		"dir":    fsys.Dir(t.TempDir()),
	}
	tests := []struct {
		offset, length int64
		want           string
	}{
		{0, -1, "0123456789"},
		{3, -1, "3456789"},
		{3, 4, "3456"},
		{8, 10, "89"},
		{10, -1, ""},
		{20, 5, ""},
		{0, 0, ""},
	}
	for name, f := range trees {
		ro, ok := f.(fsys.RangeOpener)
		if !ok {
			t.Fatalf("%s is not a fsys.RangeOpener", name)
		}
		write(t, f, "f", "0123456789", 0o644)
		for _, tc := range tests {
			rc, err := ro.OpenRange(context.Background(), "f", tc.offset, tc.length)
			if err != nil {
				t.Fatalf("%s.OpenRange(%d, %d) error = %v", name, tc.offset, tc.length, err)
			}
			got, err := io.ReadAll(rc)
			if err != nil {
				t.Fatalf("reading the range error = %v", err)
			}
			if err := rc.Close(); err != nil {
				t.Fatalf("closing the range error = %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("%s.OpenRange(%d, %d) = %q, want %q", name, tc.offset, tc.length, got, tc.want)
			}
		}
		if _, err := ro.OpenRange(context.Background(), "f", -1, 1); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("%s.OpenRange(-1, 1) error = %v, want %v", name, err, fs.ErrInvalid)
		}
		if _, err := ro.OpenRange(context.Background(), "missing", 0, 1); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s.OpenRange(missing) error = %v, want %v", name, err, fs.ErrNotExist)
		}
	}
}

func TestOpenPinnedKeepsTheVersionItOpened(t *testing.T) {
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		tree := newTree(t, newFS)
		ctx := context.Background()
		const old = "the old version of the file"
		write(t, tree, "f", old, 0o644)
		f, err := fsys.OpenPinned(ctx, tree, "f")
		if err != nil {
			t.Fatalf("FS.OpenPinned(f) error = %v", err)
		}
		write(t, tree, "f", "new", 0o644)
		if got := read(t, tree, "f"); got != "new" {
			t.Fatalf("FS.Open(f) after the write = %q, want %q", got, "new")
		}
		got := make([]byte, len(old))
		if _, err := f.ReadAt(got, 0); err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("PinnedFile.ReadAt(f, 0) error = %v", err)
		}
		if string(got) != old {
			t.Fatalf("PinnedFile.ReadAt(f, 0) = %q, want the old version %q", got, old)
		}
		tail := make([]byte, 4)
		if _, err := f.ReadAt(tail, int64(len(old)-len(tail))); err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("PinnedFile.ReadAt(f, tail) error = %v", err)
		}
		if string(tail) != old[len(old)-len(tail):] {
			t.Fatalf("PinnedFile.ReadAt(f, tail) = %q, want %q", tail, old[len(old)-len(tail):])
		}
		if n, err := f.ReadAt(make([]byte, 1), int64(len(old))); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("PinnedFile.ReadAt(f, end) = %d, %v, want 0, io.EOF", n, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("PinnedFile.Close() error = %v", err)
		}
		if _, err := fsys.OpenPinned(ctx, tree, "missing"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("FS.OpenPinned(missing) error = %v, want fs.ErrNotExist", err)
		}
	})
}

func TestReadDirDescribesEntriesAsStat(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		ctx := context.Background()
		write(t, f, "d/file", "data", 0o755)
		if err := f.Symlink(ctx, "file", "d/link"); err != nil {
			t.Fatalf("FS.Symlink() error = %v", err)
		}
		if err := f.Mkdir(ctx, "d/sub", 0o700); err != nil {
			t.Fatalf("FS.Mkdir() error = %v", err)
		}
		got, err := f.ReadDir(ctx, "d")
		if err != nil {
			t.Fatalf("FS.ReadDir() error = %v", err)
		}
		var want []fsys.Info
		for _, p := range []string{"d/file", "d/link", "d/sub"} {
			want = append(want, stat(t, f, p))
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Fatalf("FS.ReadDir() wrong result (-want +got) diff = %s", diff)
		}
	})
}

func TestChangesOfManyWaitersSeeEveryWrite(t *testing.T) {
	t.Parallel()
	forEach(t, func(t *testing.T, newFS func(int) fsys.FS) {
		f := newTree(t, newFS)
		_, start := changes(t, f, "")
		const waiters, files = 8, 20
		var wg sync.WaitGroup
		seen := make([]map[string]bool, waiters)
		for i := range waiters {
			seen[i] = map[string]bool{}
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				cursor := start
				for len(seen[i]) < files {
					got, next, err := f.Changes(ctx, cursor)
					if err == nil && ctx.Err() != nil {
						err = ctx.Err()
					}
					if err != nil {
						t.Errorf("FS.Changes() error = %v, saw %d of %d files", err, len(seen[i]), files)
						return
					}
					for _, c := range got {
						seen[i][c.Path] = true
					}
					cursor = next
				}
			})
		}
		for i := range files {
			write(t, f, fmt.Sprintf("f%02d", i), "x", 0o644)
		}
		wg.Wait()
	})
}
