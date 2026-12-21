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

//go:build linux

package fusefs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/core/fsys"
)

// closeQuietly closes f at the end of a test that may have failed with it
// open, which would keep its mount busy.
func closeQuietly(t *testing.T, f *os.File) {
	if err := f.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		t.Errorf("closing %s error = %v", f.Name(), err)
	}
}

func put(t *testing.T, tree fsys.FS, p, data string, mode fs.FileMode) {
	t.Helper()
	if _, err := tree.Write(context.Background(), p, strings.NewReader(data), mode, ""); err != nil {
		t.Fatalf("FS.Write(%q) error = %v", p, err)
	}
}

func get(t *testing.T, tree fsys.FS, p string) string {
	t.Helper()
	rc, err := tree.Open(context.Background(), p)
	if err != nil {
		t.Fatalf("FS.Open(%q) error = %v", p, err)
	}
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("reading %q error = %v", p, err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("closing %q error = %v", p, err)
	}
	return string(data)
}

func TestMountReadsAndWrites(t *testing.T) {
	t.Parallel()
	dir, tree := mountTree(t, Options{})
	put(t, tree, "src/main.go", "package main", 0o644)

	got, err := os.ReadFile(filepath.Join(dir, "src/main.go"))
	if err != nil || string(got) != "package main" {
		t.Fatalf("os.ReadFile(src/main.go) = %q, %v, want the tree's file", got, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src/new.go"), []byte("package new"), 0o644); err != nil {
		t.Fatalf("os.WriteFile(src/new.go) error = %v", err)
	}
	if got := get(t, tree, "src/new.go"); got != "package new" {
		t.Fatalf("the tree's src/new.go = %q, want what was written", got)
	}
	put(t, tree, "src/main.go", "package changed", 0o644)
	if got, err := os.ReadFile(filepath.Join(dir, "src/main.go")); err != nil || string(got) != "package changed" {
		t.Fatalf("os.ReadFile(src/main.go) after the tree changed it = %q, %v, want the change", got, err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "src"))
	if err != nil {
		t.Fatalf("os.ReadDir(src) error = %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if diff := cmp.Diff([]string{"main.go", "new.go"}, names); diff != "" {
		t.Fatalf("os.ReadDir(src) wrong names (-want +got) diff = %s", diff)
	}
}

func TestMountKeepsFileVersionWhenReplaced(t *testing.T) {
	t.Parallel()
	dir, tree := mountTree(t, Options{})
	old := strings.Repeat("old line\n", 2048)
	put(t, tree, "log", old, 0o644)

	f, err := os.Open(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatalf("os.Open(log) error = %v", err)
	}
	t.Cleanup(func() { closeQuietly(t, f) })
	if err := os.WriteFile(filepath.Join(dir, "log.tmp"), []byte("new"), 0o644); err != nil {
		t.Fatalf("os.WriteFile(log.tmp) error = %v", err)
	}
	if err := os.Rename(filepath.Join(dir, "log.tmp"), filepath.Join(dir, "log")); err != nil {
		t.Fatalf("os.Rename(log.tmp, log) error = %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "log")); err != nil || string(got) != "new" {
		t.Fatalf("os.ReadFile(log) after the write = %q, %v, want the new contents", got, err)
	}
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("reading the open log error = %v", err)
	}
	if string(got) != old {
		t.Fatalf("the open log = %d bytes, want the %d bytes it opened", len(got), len(old))
	}
	tail := make([]byte, 8)
	if _, err := f.ReadAt(tail, int64(len(old)-len(tail))); err != nil {
		t.Fatalf("reading the tail of the open log error = %v", err)
	}
	if string(tail) != old[len(old)-len(tail):] {
		t.Fatalf("the tail of the open log = %q, want %q", tail, old[len(old)-len(tail):])
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing log error = %v", err)
	}
}

// TestMountWritesWholeFilesOnClose runs alone: a fork in this process,
// such as by another test, closes the child's copy of the open file when
// it execs, which flushes the file to the tree, as every close does.
func TestMountWritesWholeFilesOnClose(t *testing.T) {
	dir, tree := mountTree(t, Options{})
	put(t, tree, "log", "one\n", 0o644)

	f, err := os.OpenFile(filepath.Join(dir, "log"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("os.OpenFile(log) error = %v", err)
	}
	t.Cleanup(func() { closeQuietly(t, f) })
	if _, err := f.WriteString("two\n"); err != nil {
		t.Fatalf("writing log error = %v", err)
	}
	if got := get(t, tree, "log"); got != "one\n" {
		t.Fatalf("the tree's log before the close = %q, want the old contents", got)
	}
	if fi, err := os.Stat(filepath.Join(dir, "log")); err != nil || fi.Size() != 8 {
		t.Fatalf("os.Stat(log) while it is written = %v, %v, want the buffered size 8", fi, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing log error = %v", err)
	}
	if got := get(t, tree, "log"); got != "one\ntwo\n" {
		t.Fatalf("the tree's log after the close = %q, want both lines", got)
	}
	if err := os.Truncate(filepath.Join(dir, "log"), 3); err != nil {
		t.Fatalf("os.Truncate(log) error = %v", err)
	}
	if got := get(t, tree, "log"); got != "one" {
		t.Fatalf("the tree's log after the truncate = %q, want %q", got, "one")
	}
}

func TestMountKeepsModesLinksAndRenames(t *testing.T) {
	t.Parallel()
	dir, tree := mountTree(t, Options{})
	ctx := context.Background()

	script := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile(run.sh) error = %v", err)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatalf("os.Chmod(run.sh) error = %v", err)
	}
	if info, err := tree.Stat(ctx, "run.sh"); err != nil || info.Mode != 0o755 {
		t.Fatalf("the tree's run.sh = %+v, %v, want mode 0755", info, err)
	}
	if err := os.Symlink("run.sh", filepath.Join(dir, "link")); err != nil {
		t.Fatalf("os.Symlink() error = %v", err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "link")); err != nil || target != "run.sh" {
		t.Fatalf("os.Readlink(link) = %q, %v, want run.sh", target, err)
	}
	if info, err := tree.Stat(ctx, "link"); err != nil || info.Target != "run.sh" {
		t.Fatalf("the tree's link = %+v, %v, want a symlink to run.sh", info, err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "a/b"), 0o755); err != nil {
		t.Fatalf("os.MkdirAll(a/b) error = %v", err)
	}
	if err := os.Rename(script, filepath.Join(dir, "a/b/run.sh")); err != nil {
		t.Fatalf("os.Rename() error = %v", err)
	}
	if got := get(t, tree, "a/b/run.sh"); got != "#!/bin/sh\n" {
		t.Fatalf("the tree's a/b/run.sh = %q, want the moved script", got)
	}
	if err := os.Remove(filepath.Join(dir, "a")); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("os.Remove() of a full directory error = %v, want %v", err, syscall.ENOTEMPTY)
	}
	if err := os.RemoveAll(filepath.Join(dir, "a")); err != nil {
		t.Fatalf("os.RemoveAll(a) error = %v", err)
	}
	if _, err := tree.Stat(ctx, "a"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the tree's a after the removal error = %v, want %v", err, fs.ErrNotExist)
	}
	if _, err := os.OpenFile(filepath.Join(dir, "link"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("os.OpenFile(O_EXCL) of an existing entry error = %v, want %v", err, fs.ErrExist)
	}
}

func TestMountDropsWritesOfRemovedFiles(t *testing.T) {
	t.Parallel()
	dir, tree := mountTree(t, Options{})
	f, err := os.Create(filepath.Join(dir, "tmp"))
	if err != nil {
		t.Fatalf("os.Create(tmp) error = %v", err)
	}
	t.Cleanup(func() { closeQuietly(t, f) })
	if _, err := f.WriteString("scratch"); err != nil {
		t.Fatalf("writing tmp error = %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "tmp")); err != nil {
		t.Fatalf("os.Remove(tmp) error = %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing tmp error = %v", err)
	}
	infos, err := tree.ReadDir(context.Background(), ".")
	if err != nil {
		t.Fatalf("FS.ReadDir(.) error = %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("FS.ReadDir(.) after closing a removed file = %v, want nothing", infos)
	}
}

// runWhileFlushed calls step while processes start, each of which inherits
// the open files of the test until it execs and closes them, which flushes
// them.
func runWhileFlushed(t *testing.T, rounds int, step func(round int)) {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if err := exec.Command("true").Run(); err != nil {
				done <- err
				return
			}
		}
	}()
	defer func() {
		close(stop)
		if err := <-done; err != nil {
			t.Errorf("running true error = %v", err)
		}
	}()
	for i := range rounds {
		step(i)
	}
}

func TestMountDropsWritesOfFilesRemovedWhileOthersClose(t *testing.T) {
	t.Parallel()
	dir, tree := mountTree(t, Options{})
	runWhileFlushed(t, 500, func(round int) {
		f, err := os.Create(filepath.Join(dir, "tmp"))
		if err != nil {
			t.Fatalf("os.Create(tmp) error = %v", err)
		}
		if _, err := f.WriteString("scratch"); err != nil {
			closeQuietly(t, f)
			t.Fatalf("writing tmp error = %v", err)
		}
		if err := os.Remove(filepath.Join(dir, "tmp")); err != nil {
			closeQuietly(t, f)
			t.Fatalf("os.Remove(tmp) error = %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("closing tmp error = %v", err)
		}
		infos, err := tree.ReadDir(context.Background(), ".")
		if err != nil {
			t.Fatalf("FS.ReadDir(.) error = %v", err)
		}
		if len(infos) != 0 {
			t.Fatalf("FS.ReadDir(.) after closing a removed file, round %d = %v, want nothing", round, infos)
		}
	})
}

func TestMountWritesFilesRenamedWhileOthersClose(t *testing.T) {
	t.Parallel()
	dir, tree := mountTree(t, Options{})
	runWhileFlushed(t, 500, func(round int) {
		f, err := os.Create(filepath.Join(dir, "a"))
		if err != nil {
			t.Fatalf("os.Create(a) error = %v", err)
		}
		if _, err := f.WriteString("scratch"); err != nil {
			closeQuietly(t, f)
			t.Fatalf("writing a error = %v", err)
		}
		if err := os.Rename(filepath.Join(dir, "a"), filepath.Join(dir, "b")); err != nil {
			closeQuietly(t, f)
			t.Fatalf("os.Rename(a, b) error = %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("closing b error = %v", err)
		}
		infos, err := tree.ReadDir(context.Background(), ".")
		if err != nil {
			t.Fatalf("FS.ReadDir(.) error = %v", err)
		}
		if len(infos) != 1 || infos[0].Path != "b" || get(t, tree, "b") != "scratch" {
			t.Fatalf("FS.ReadDir(.) after closing a renamed file, round %d = %v, want b with what was written", round, infos)
		}
		if err := tree.Remove(context.Background(), "b"); err != nil {
			t.Fatalf("FS.Remove(b) error = %v", err)
		}
	})
}

func TestMountBoundsBuffers(t *testing.T) {
	t.Parallel()
	dir, _ := mountTree(t, Options{MaxFileBytes: 1 << 10, MaxOpenBytes: 1 << 20})
	err := os.WriteFile(filepath.Join(dir, "big"), make([]byte, 2<<10), 0o644)
	if !errors.Is(err, syscall.EFBIG) {
		t.Fatalf("os.WriteFile() past the limit error = %v, want %v", err, syscall.EFBIG)
	}
}

func TestMountReadOnly(t *testing.T) {
	t.Parallel()
	dir, tree := mountTree(t, Options{ReadOnly: true})
	put(t, tree, "f", "x", 0o644)
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("y"), 0o644); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("os.WriteFile() on a read-only mount error = %v, want %v", err, syscall.EROFS)
	}
}

// cancelable is a tree whose writes fail once their context ends, as the
// client of a file server does.
type cancelable struct{ fsys.FS }

func (c cancelable) Write(ctx context.Context, p string, r io.Reader, mode fs.FileMode, ifVersion string) (fsys.Info, error) {
	if err := ctx.Err(); err != nil {
		return fsys.Info{}, err
	}
	return c.FS.Write(ctx, p, r, mode, ifVersion)
}

func TestInterruptsDontCancelOperations(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tree := fsys.Memory()
	if _, err := (detached{cancelable{tree}}).Write(ctx, "f", strings.NewReader("x"), 0o644, ""); err != nil {
		t.Fatalf("detached.Write() with an interrupted context error = %v, want nil", err)
	}
	if got := get(t, tree, "f"); got != "x" {
		t.Fatalf("the tree's f = %q, want %q", got, "x")
	}
}

func TestMountListsDirectoryWithOneRequest(t *testing.T) {
	t.Parallel()
	dir, tree, probe := mountProbedTree(t, Options{})
	const files = 20
	for i := range files {
		put(t, tree, fmt.Sprintf("d/f%02d", i), "x", 0o644)
	}
	before := probe()
	entries, err := os.ReadDir(filepath.Join(dir, "d"))
	if err != nil {
		t.Fatalf("os.ReadDir(d) error = %v", err)
	}
	for _, e := range entries {
		if fi, err := e.Info(); err != nil || fi.Size() != 1 {
			t.Fatalf("DirEntry.Info(%s) = %v, %v, want a file of 1 byte", e.Name(), fi, err)
		}
	}
	if len(entries) != files {
		t.Fatalf("os.ReadDir(d) = %d entries, want %d", len(entries), files)
	}
	after := probe()
	if got := after.ReadDirs - before.ReadDirs; got != 1 {
		t.Fatalf("listing d took %d listings of the tree, want 1", got)
	}
	if got := after.Stats - before.Stats; got > 2 {
		t.Fatalf("listing d took %d stats of the tree, want at most 2", got)
	}
}

func TestMountReadsRangesOfFiles(t *testing.T) {
	t.Parallel()
	dir, tree, probe := mountProbedTree(t, Options{})
	data := make([]byte, 4<<20)
	for i := range data {
		data[i] = byte(i % 251)
	}
	put(t, tree, "big", string(data), 0o644)

	f, err := os.Open(filepath.Join(dir, "big"))
	if err != nil {
		t.Fatalf("os.Open(big) error = %v", err)
	}
	t.Cleanup(func() { closeQuietly(t, f) })
	before := probe()
	const off = 3 << 20
	got := make([]byte, 4096)
	if _, err := f.ReadAt(got, off); err != nil {
		t.Fatalf("reading big at %d error = %v", off, err)
	}
	if !bytes.Equal(got, data[off:off+4096]) {
		t.Fatalf("reading big at %d returned other bytes than the file has", off)
	}
	after := probe()
	if n := after.UnboundedRanges - before.UnboundedRanges; n != 0 {
		t.Fatalf("a read of 4096 bytes opened %d ranges to the end of the file, want 0", n)
	}
	if n := after.Streamed - before.Streamed; n >= 1<<20 {
		t.Fatalf("a read of 4096 bytes at %d streamed %d bytes of the file, want less than 1 MiB", off, n)
	}
	long := make([]byte, 512<<10)
	if _, err := f.ReadAt(long, 1<<20+1); err != nil {
		t.Fatalf("reading big at %d error = %v", 1<<20+1, err)
	}
	if !bytes.Equal(long, data[1<<20+1:1<<20+1+len(long)]) {
		t.Fatalf("reading %d bytes of big at %d returned other bytes than the file has", len(long), 1<<20+1)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing big error = %v", err)
	}

	whole, err := os.ReadFile(filepath.Join(dir, "big"))
	if err != nil {
		t.Fatalf("os.ReadFile(big) error = %v", err)
	}
	if !bytes.Equal(whole, data) {
		t.Fatalf("os.ReadFile(big) = %d bytes, want the %d bytes of the file", len(whole), len(data))
	}
}

func TestMountTruncatesWithoutReadingTheFile(t *testing.T) {
	t.Parallel()
	dir, tree, probe := mountProbedTree(t, Options{})
	put(t, tree, "f", strings.Repeat("x", 1<<20), 0o644)
	before := probe()
	f, err := os.OpenFile(filepath.Join(dir, "f"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("os.OpenFile(f) error = %v", err)
	}
	t.Cleanup(func() { closeQuietly(t, f) })
	if err := f.Truncate(0); err != nil {
		t.Fatalf("truncating f error = %v", err)
	}
	if _, err := f.WriteString("new"); err != nil {
		t.Fatalf("writing f error = %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing f error = %v", err)
	}
	if err := os.Truncate(filepath.Join(dir, "f"), 0); err != nil {
		t.Fatalf("os.Truncate(f) error = %v", err)
	}
	if n := probe().Opens - before.Opens; n != 0 {
		t.Fatalf("truncating f to 0 opened it %d times, want 0", n)
	}
	if got := get(t, tree, "f"); got != "" {
		t.Fatalf("the tree's f = %q, want it empty", got)
	}
}

func TestMountRemovesFilesWhileAnotherIsWritten(t *testing.T) {
	t.Parallel()
	dir, tree, probe := mountProbedTree(t, Options{})
	put(t, tree, "other", "x", 0o644)
	put(t, tree, "moved", "y", 0o644)
	f, err := os.Create(filepath.Join(dir, "held"))
	if err != nil {
		t.Fatalf("os.Create(held) error = %v", err)
	}
	t.Cleanup(func() { closeQuietly(t, f) })
	if _, err := f.WriteString("data"); err != nil {
		t.Fatalf("writing held error = %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- f.Close() }()
	released := false
	release := func() {
		if !released {
			released = true
			put(t, tree, "release", "", 0o644)
		}
	}
	t.Cleanup(release)
	for deadline := time.Now().Add(time.Minute); probe().Held == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("closing held didn't write it to the tree")
		}
	}

	changed := make(chan error, 1)
	go func() {
		err := os.Remove(filepath.Join(dir, "other"))
		if err == nil {
			err = os.Rename(filepath.Join(dir, "moved"), filepath.Join(dir, "renamed"))
		}
		changed <- err
	}()
	select {
	case err := <-changed:
		if err != nil {
			t.Fatalf("removing and renaming other files error = %v", err)
		}
	case <-time.After(10 * time.Second):
		release()
		t.Fatalf("removing and renaming other files waited for the write of held")
	}
	release()
	if err := <-closed; err != nil {
		t.Fatalf("closing held error = %v", err)
	}
	if got := get(t, tree, "held"); got != "data" {
		t.Fatalf("the tree's held = %q, want %q", got, "data")
	}
}

func TestErrno(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want syscall.Errno
	}{
		{name: "missing", err: fs.ErrNotExist, want: syscall.ENOENT},
		{name: "full tree", err: &fs.PathError{Op: "write", Path: "f", Err: fsys.ErrFull}, want: syscall.ENOSPC},
		{name: "other", err: errors.New("broken"), want: syscall.EIO},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := errno(tc.err); got != tc.want {
				t.Fatalf("errno(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
