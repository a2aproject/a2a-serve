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

package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/clierr"
	"github.com/a2aproject/a2a-serve/internal/controlapi"
	"github.com/a2aproject/a2a-serve/internal/fsutil"
)

func TestReadFrom(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		content    string
		offset     int64
		wantLines  []string
		wantOffset int64
	}{
		{name: "from start", content: "a\nb\n", wantLines: []string{"a", "b"}, wantOffset: 4},
		{name: "after offset", content: "a\nb\n", offset: 2, wantLines: []string{"b"}, wantOffset: 4},
		{name: "partial line", content: "a\nb", wantLines: []string{"a"}, wantOffset: 2},
		{name: "replaced file", content: "new\n", offset: 100, wantLines: []string{"new"}, wantOffset: 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "server.log")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			lines, offset, err := readFrom(path, tc.offset)
			if err != nil {
				t.Fatalf("readFrom() error = %v", err)
			}
			if diff := cmp.Diff(tc.wantLines, lines); diff != "" {
				t.Fatalf("readFrom() wrong result (-want +got) diff = %s", diff)
			}
			if offset != tc.wantOffset {
				t.Fatalf("readFrom() offset = %d, want %d", offset, tc.wantOffset)
			}
		})
	}
}

func TestStartForegroundWhileRunningLeavesTheLogAlone(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("advisory locks are no-ops on this platform")
	}
	dir, err := agentdir.Open(t.TempDir())
	if err != nil {
		t.Fatalf("agentdir.Open() error = %v", err)
	}
	if err := dir.SaveConfig(&agentdir.Config{Name: "coder", Harness: "opencode"}); err != nil {
		t.Fatalf("SaveConfig() error = %v", err)
	}
	release, err := fsutil.TryLock(dir.LockPath())
	if err != nil {
		t.Fatalf("fsutil.TryLock() error = %v", err)
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Errorf("release() error = %v", err)
		}
	})
	big := strings.Repeat("x", maxLogSize+1)
	if err := os.WriteFile(dir.LogPath(), []byte(big), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	err = Start(context.Background(), dir, StartOptions{Out: io.Discard, Quiet: true, BusyWait: time.Second})
	if err == nil || !strings.Contains(err.Error(), "is starting or stopping") {
		t.Fatalf("Start() error = %v, want a starting or stopping error", err)
	}
	data, err := os.ReadFile(dir.LogPath())
	if err != nil {
		t.Fatalf("reading the log error = %v", err)
	}
	if string(data) != big {
		t.Fatalf("Start() changed the running agent's log to %d bytes, want %d", len(data), len(big))
	}
	if _, err := os.Stat(dir.LogPath() + ".1"); !os.IsNotExist(err) {
		t.Fatalf("Start() rotated the running agent's log: os.Stat() error = %v", err)
	}
}

func TestWaitReadyFailsWhenServerStops(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on this platform")
	}
	dir := newAgent(t)
	var log bytes.Buffer
	log.WriteString("pulling the harness image\n")
	log.WriteString(stopRecord(42, "pulling the image: exit status 1"))
	if err := os.WriteFile(dir.LogPath(), log.Bytes(), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err := waitReady(ctx, dir, 0, 0, nil, io.Discard)

	if err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("waitReady() error = %v, want the error the server stopped with", err)
	}
}

func TestWaitReadyReportsServerErrorOnce(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on this platform")
	}
	type result struct {
		Out, Message, Hint string
	}
	tests := []struct {
		name string
		log  string
		want result
	}{
		{
			name: "error and hint the server printed",
			log: "✓ opencode is running (ACP)\n" +
				stopRecord(42, "listening on localhost:1: address already in use") +
				"Error: listening on localhost:1: address already in use\n" +
				"hint: pick another port\n",
			want: result{
				Out:     "✓ opencode is running (ACP)\n",
				Message: "the server exited: listening on localhost:1: address already in use",
				Hint:    "pick another port",
			},
		},
		{
			name: "error the server printed before logging",
			log:  "Error: the server is already running in /a (a2a-serve status)\n",
			want: result{Message: "the server exited: the server is already running in /a (a2a-serve status)"},
		},
		{
			name: "errors of two servers",
			log: "Error: the server is already running in /a (a2a-serve status)\n" +
				"Error: the server is already running in /a (a2a-serve status)\n",
			want: result{Message: "the server exited: the server is already running in /a (a2a-serve status)"},
		},
		{
			name: "error before the progress of another server",
			log: "Error: the server is already running in /a (a2a-serve status)\n" +
				"hint: run a2a-serve status\n" +
				"✓ opencode is running (ACP)\n" +
				"hint: not part of the error\n",
			want: result{
				Out:     "✓ opencode is running (ACP)\nhint: not part of the error\n",
				Message: "the server exited: the server is already running in /a (a2a-serve status)",
				Hint:    "run a2a-serve status",
			},
		},
		{
			name: "stop record of another server first",
			log: stopRecord(7, "the server is already running in /a (a2a-serve status)") +
				"Error: the server is already running in /a (a2a-serve status)\n" +
				"✓ opencode is running (ACP)\n" +
				stopRecord(42, "listening on localhost:1: address already in use") +
				"Error: listening on localhost:1: address already in use\n" +
				"hint: pick another port\n",
			want: result{
				Out:     "✓ opencode is running (ACP)\n",
				Message: "the server exited: listening on localhost:1: address already in use",
				Hint:    "pick another port",
			},
		},
		{
			name: "stopped while starting",
			log:  "pulling the harness image\n" + cleanStopRecord(42),
			want: result{
				Out:     "pulling the harness image\n",
				Message: "the server was stopped before it was ready",
				Hint:    "start it again with `a2a-serve start --detach`",
			},
		},
		{
			name: "stop record only",
			log:  "pulling the harness image\n" + stopRecord(42, "pulling the image: exit status 1"),
			want: result{
				Out:     "pulling the harness image\n",
				Message: "the server exited: pulling the image: exit status 1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := newAgent(t)
			if err := os.WriteFile(dir.LogPath(), []byte(tt.log), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var out bytes.Buffer

			_, err := waitReady(ctx, dir, 0, 42, exitedProcess(), &out)

			ce := clierr.Classify(err)
			if ce == nil {
				t.Fatalf("waitReady() error = nil, want the error the server exited with")
			}
			got := result{Out: out.String(), Message: ce.Message, Hint: ce.Hint}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Fatalf("waitReady() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestStartWhileRunningNamesTheRunningAgent(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on this platform")
	}
	for name, mode := range map[string]Mode{"foreground": Foreground, "detached": Detached} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := newAgent(t)
			if err := dir.SaveConfig(&agentdir.Config{Name: "other", Harness: "opencode"}); err != nil {
				t.Fatalf("SaveConfig() error = %v", err)
			}
			if mode == Foreground {
				release, err := dir.Lock()
				if err != nil {
					t.Fatalf("Lock() error = %v", err)
				}
				t.Cleanup(func() {
					if err := release(); err != nil {
						t.Errorf("release() error = %v", err)
					}
				})
			}
			serveControl(t, dir, &fakeControl{pid: 4242})

			var out strings.Builder
			if err := Start(t.Context(), dir, StartOptions{Mode: mode, Quiet: true, Out: &out}); err != nil {
				t.Fatalf("Start() error = %v", err)
			}

			if want := "✓ coder (pid 4242) is already running (a2a-serve status)\n"; out.String() != want {
				t.Fatalf("Start() output = %q, want %q", out.String(), want)
			}
		})
	}
}

func TestStartServiceWhileRunning(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on this platform")
	}
	type result struct {
		Out, Message, Hint string
		Exit               int
	}
	tests := []struct {
		name     string
		services fakeServices
		want     result
	}{
		{
			name:     "service installed",
			services: fakeServices{installed: true},
			want:     result{Out: "✓ coder (pid 4242) is already running (a2a-serve status)\n"},
		},
		{
			name: "no service",
			want: result{
				Message: "coder is already running without a user service",
				Hint:    "run `a2a-serve stop`, then `a2a-serve start --service`",
				Exit:    2,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := newAgent(t)
			serveControl(t, dir, &fakeControl{pid: 4242})

			var out strings.Builder
			err := Start(t.Context(), dir, StartOptions{Mode: Service, Quiet: true, Out: &out, Services: tc.services})
			got := result{Out: out.String()}
			if err != nil {
				ce := clierr.Classify(err)
				got.Message, got.Hint, got.Exit = ce.Message, ce.Hint, ce.Exit
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("Start() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestWaitReadyIgnoresStopRecordOfAnotherServer(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on this platform")
	}
	dir := newAgent(t)
	log := stopRecord(7, "the server is already running in /a (a2a-serve status)") +
		"Error: the server is already running in /a (a2a-serve status)\n" +
		"hint: run a2a-serve status\n" +
		"✓ opencode is running (ACP)\n" +
		readyRecord(42)
	if err := os.WriteFile(dir.LogPath(), []byte(log), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	serveControl(t, dir, &fakeControl{pid: 42})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer

	if _, err := waitReady(ctx, dir, 0, 42, nil, &out); err != nil {
		t.Fatalf("waitReady() error = %v", err)
	}
	if want := "✓ opencode is running (ACP)\n"; out.String() != want {
		t.Fatalf("waitReady() output = %q, want %q", out.String(), want)
	}
}

func TestWaitReadyRelaysTheSummaryPrintedAfterTheServerAnswers(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on this platform")
	}
	dir := newAgent(t)
	if err := os.WriteFile(dir.LogPath(), []byte("✓ opencode is running (ACP)\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	serveControl(t, dir, &fakeControl{pid: 42})
	go func() {
		time.Sleep(500 * time.Millisecond)
		f, err := os.OpenFile(dir.LogPath(), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Errorf("OpenFile() error = %v", err)
			return
		}
		if _, err := f.WriteString("→ link yourself as owner: https://t.me/bot?start=CODE   (15 min)\n" + readyRecord(42)); err != nil {
			t.Errorf("WriteString() error = %v", err)
		}
		if err := f.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer

	if _, err := waitReady(ctx, dir, 0, 42, nil, &out); err != nil {
		t.Fatalf("waitReady() error = %v", err)
	}
	if want := "✓ opencode is running (ACP)\n→ link yourself as owner: https://t.me/bot?start=CODE   (15 min)\n"; out.String() != want {
		t.Fatalf("waitReady() output = %q, want %q", out.String(), want)
	}
}

func TestWaitReadyWaitsForItsServerWhenAnotherAnswers(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on this platform")
	}
	dir := newAgent(t)
	serveControl(t, dir, &fakeControl{pid: 4242})
	exited := make(chan struct{})
	type result struct {
		st  *controlapi.Status
		err error
	}
	done := make(chan result, 1)
	go func() {
		st, err := waitReady(t.Context(), dir, 0, 42, exited, io.Discard)
		done <- result{st, err}
	}()

	select {
	case r := <-done:
		t.Fatalf("waitReady() = %+v, %v while its server runs, want it to wait for the server to exit", r.st, r.err)
	case <-time.After(time.Second):
	}
	close(exited)
	r := <-done
	if r.err != nil {
		t.Fatalf("waitReady() error = %v", r.err)
	}
	if r.st == nil || r.st.PID != 4242 {
		t.Fatalf("waitReady() = %+v, want the status of the server with pid 4242", r.st)
	}
}

// stopRecord is the record a server with pid logs when it stops with err.
func cleanStopRecord(pid int) string {
	var b bytes.Buffer
	logCleanStop(slog.New(slog.NewTextHandler(&b, nil)), pid)
	return b.String()
}

func readyRecord(pid int) string {
	var b bytes.Buffer
	logReady(slog.New(slog.NewTextHandler(&b, nil)), pid)
	return b.String()
}

func stopRecord(pid int, err string) string {
	var b bytes.Buffer
	logStop(slog.New(slog.NewTextHandler(&b, nil)), pid, errors.New(err))
	return b.String()
}

func TestWaitReadyKeepsWaitingAfterStopRecordOfAnotherServer(t *testing.T) {
	t.Parallel()
	dir := newAgent(t)
	log := stopRecord(7, "the server is already running in /a (a2a-serve status)") +
		"Error: the server is already running in /a (a2a-serve status)\n"
	if err := os.WriteFile(dir.LogPath(), []byte(log), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	_, err := waitReady(ctx, dir, 0, 42, nil, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waitReady() error = %v, want %v", err, context.DeadlineExceeded)
	}
}

func exitedProcess() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

func TestStartForegroundWhileRunning(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on this platform")
	}
	dir := newAgent(t)
	release, err := dir.Lock()
	if err != nil {
		t.Fatalf("Lock() error = %v", err)
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Errorf("release() error = %v", err)
		}
	})
	serveControl(t, dir, &fakeControl{pid: 4242})

	var out strings.Builder
	if err := Start(t.Context(), dir, StartOptions{Mode: Foreground, Quiet: true, Out: &out}); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if want := "✓ coder (pid 4242) is already running (a2a-serve status)\n"; out.String() != want {
		t.Fatalf("Start() output = %q, want %q", out.String(), want)
	}
}

func TestStartWaitsForAServerStartingOrStopping(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("advisory locks are no-ops on this platform")
	}
	tests := []struct {
		name string
		// serves makes the server answer, as one that finished starting;
		// otherwise it releases the lock, as one that finished stopping.
		serves  bool
		wantRun bool
	}{
		{name: "server finishes stopping"},
		{name: "server finishes starting", serves: true, wantRun: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := newAgent(t)
			release, err := dir.Lock()
			if err != nil {
				t.Fatalf("Lock() error = %v", err)
			}
			t.Cleanup(func() {
				if !tc.serves {
					return
				}
				if err := release(); err != nil {
					t.Errorf("release() error = %v", err)
				}
			})
			type result struct {
				st  *controlapi.Status
				err error
			}
			done := make(chan result, 1)
			go func() {
				st, err := settle(t.Context(), dir, time.Minute)
				done <- result{st, err}
			}()
			time.Sleep(500 * time.Millisecond)
			if tc.serves {
				serveControl(t, dir, &fakeControl{})
			} else if err := release(); err != nil {
				t.Fatalf("release() error = %v", err)
			}

			r := <-done
			st, err := r.st, r.err

			if err != nil {
				t.Fatalf("settle() error = %v", err)
			}
			if got := st != nil; got != tc.wantRun {
				t.Fatalf("settle() found a running server = %v, want %v", got, tc.wantRun)
			}
		})
	}
}

func TestDetachedChildOfConcurrentStartLeavesNoProgressLine(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on this platform")
	}
	dir := newAgent(t)
	serveControl(t, dir, &fakeControl{pid: 4242})
	if err := os.MkdirAll(filepath.Dir(dir.LogPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	log, err := os.OpenFile(dir.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := log.Close(); err != nil {
			t.Errorf("closing the log: %v", err)
		}
	})

	if err := Start(t.Context(), dir, StartOptions{Mode: Foreground, Quiet: true, Out: log}); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	data, err := os.ReadFile(dir.LogPath())
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		if isProgress(strings.TrimSpace(line)) {
			t.Fatalf("log line %q is a progress line, which a detached start would relay", line)
		}
	}
	if !strings.Contains(string(data), "already running") {
		t.Fatalf("log = %q, want a record that the server already runs", data)
	}
}
