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
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/a2aproject/a2a-serve/core/fsys"
)

// TestDirDoesNotHangOnAFIFOSwappedIn exchanges a file and a directory with
// a FIFO while the tree opens and lists them. Opening the FIFO for reading
// would block until a writer comes, so every call must return.
func TestDirDoesNotHangOnAFIFOSwappedIn(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fifo-f", "fifo-d"} {
		if err := unix.Mkfifo(filepath.Join(root, name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := fsys.Dir(root)

	var stop atomic.Bool
	var swaps sync.WaitGroup
	for _, name := range []string{"f", "d"} {
		swaps.Go(func() {
			for !stop.Load() {
				if err := unix.Renameat2(unix.AT_FDCWD, filepath.Join(root, name), unix.AT_FDCWD, filepath.Join(root, "fifo-"+name), unix.RENAME_EXCHANGE); err != nil {
					t.Errorf("exchanging %s and a FIFO error = %v", name, err)
					return
				}
			}
		})
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx := context.Background()
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
			if rc, err := f.Open(ctx, "f"); err == nil {
				if err := rc.Close(); err != nil {
					t.Errorf("closing f error = %v", err)
				}
			}
			if _, err := f.ReadDir(ctx, "d"); err != nil {
				t.Logf("listing d: %v", err)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		for _, name := range []string{"f", "d", "fifo-f", "fifo-d"} {
			if w, err := os.OpenFile(filepath.Join(root, name), os.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
				if err := w.Close(); err != nil {
					t.Logf("closing the writer of %s: %v", name, err)
				}
			}
		}
		stop.Store(true)
		swaps.Wait()
		t.Fatalf("FS.Open() or FS.ReadDir() blocked on a FIFO swapped in")
	}
	stop.Store(true)
	swaps.Wait()
}
