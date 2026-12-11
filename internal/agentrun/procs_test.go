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
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

func userKey(i int) string { return fmt.Sprintf("user:%d", i) }

// testMax bounds the processes of the pools of these tests.
const testMax = 10

// startUsers starts the agent processes of n users and returns them.
func startUsers(t *testing.T, u *procs, n int) []io.Closer {
	t.Helper()
	closers := make([]io.Closer, n)
	for i := range n {
		a := u.get(userKey(i))
		release, err := u.reserve(a)
		if err != nil {
			t.Fatalf("procs.reserve(%d) error = %v", i, err)
		}
		closers[i] = &nopCloser{}
		u.started(a, closers[i], nil)
		release()
	}
	return closers
}

func TestProcsReserveRefusesStartOverLimit(t *testing.T) {
	t.Parallel()
	u := &procs{max: testMax}
	closers := startUsers(t, u, testMax-1)
	last := u.get(userKey(testMax - 1))
	release, err := u.reserve(last)
	if err != nil {
		t.Fatalf("procs.reserve() of the last free slot error = %v", err)
	}

	if _, err := u.reserve(u.get(userKey(testMax))); !errors.As(err, new(*AgentsBusyError)) {
		t.Fatalf("procs.reserve() while the last slot starts error = %v, want an AgentsBusyError", err)
	}
	if !u.hasRoom(userKey(testMax - 1)) {
		t.Fatalf("procs.hasRoom() of the starting process = false, want true")
	}
	release()
	u.exited(u.get(userKey(0)), closers[0])
	if _, err := u.reserve(u.get(userKey(testMax))); err != nil {
		t.Fatalf("procs.reserve() after a process exited error = %v", err)
	}
}

func TestProcsHasRoom(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		running int
		busy    int
		key     string
		want    bool
	}{
		{name: "free slot", running: testMax - 1, busy: testMax - 1, key: userKey(testMax), want: true},
		{name: "idle process to stop", running: testMax, busy: testMax - 1, key: userKey(testMax), want: true},
		{name: "all busy", running: testMax, busy: testMax, key: userKey(testMax)},
		{name: "own process runs", running: testMax, busy: testMax, key: userKey(0), want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			u := &procs{max: testMax}
			startUsers(t, u, tc.running)
			for i := range tc.busy {
				u.turn(userKey(i))
			}
			if got := u.hasRoom(tc.key); got != tc.want {
				t.Fatalf("procs.hasRoom(%q) = %v, want %v", tc.key, got, tc.want)
			}
		})
	}
}

func TestProcsTurnEndFreesProcess(t *testing.T) {
	t.Parallel()
	u := &procs{max: testMax}
	startUsers(t, u, testMax)
	ends := make([]func(), testMax)
	for i := range testMax {
		ends[i] = u.turn(userKey(i))
	}
	ends[0]()
	ends[0]()
	if !u.hasRoom(userKey(testMax)) {
		t.Fatalf("procs.hasRoom() after a turn ended = false, want true")
	}
	u.turn(userKey(0))
	if u.hasRoom(userKey(testMax)) {
		t.Fatalf("procs.hasRoom() after a new turn = true, want false")
	}
}

// changedFrom reports whether a process started with another state than
// want.
func changedFrom(want string) func(any) bool {
	return func(state any) bool { return state != want }
}

type countingCloser struct{ closed int }

func (c *countingCloser) Close() error {
	c.closed++
	return nil
}

func TestProcsAdmit(t *testing.T) {
	t.Parallel()
	old, next := "shared", "read-only"
	tests := []struct {
		name       string
		busy       bool
		answer     bool
		want       string
		wantErr    error
		wantClosed int
	}{
		{name: "same sandbox", want: old},
		{name: "idle with another sandbox stops first", want: next, wantClosed: 1},
		{name: "busy with another sandbox refuses a turn", busy: true, want: next, wantErr: ErrStale},
		{name: "busy with another sandbox takes an answer", busy: true, answer: true, want: next},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u := &procs{max: testMax}
			key := userKey(0)
			proc := &countingCloser{}
			u.started(u.get(key), proc, old)
			if tt.busy {
				defer u.turn(key)()
			}

			release, err := u.admit(key, nil, changedFrom(tt.want), tt.answer)

			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("procs.admit() error = %v, want %v", err, tt.wantErr)
			}
			if proc.closed != tt.wantClosed {
				t.Fatalf("procs.admit() closed the process %d times, want %d", proc.closed, tt.wantClosed)
			}
			if err != nil {
				return
			}
			if stopped, err := u.closeStale(key, changedFrom("empty")); stopped || err != nil {
				t.Fatalf("procs.closeStale() during an admitted turn = %v, %v, want false, nil", stopped, err)
			}
			release()
		})
	}
}

func TestStopStopsTheProcessesUnderTheKey(t *testing.T) {
	t.Parallel()
	const parent, child, other = "user:a", "user:a#c", "user:b"
	r := &Runner{
		cfg: Config{Callers: fakeCallers{envs: map[string]Environment{
			parent: {Pool: "users"},
			child:  {Pool: "users", Process: &ProcessOptions{Parent: parent}},
			other:  {Pool: "users"},
		}}},
		pools: map[string]*procs{"users": {}},
	}
	p := r.pools["users"]
	closers := map[string]*countingCloser{}
	for _, key := range []string{parent, child, other} {
		a := p.get(key)
		p.setParent(a, map[string]string{child: parent}[key])
		closers[key] = &countingCloser{}
		p.started(a, closers[key], nil)
	}

	release, err := r.Stop(context.Background(), parent)
	if err != nil {
		t.Fatalf("Runner.Stop() error = %v", err)
	}
	if held := p.holdIdle(child); held != nil {
		held()
		t.Fatalf("Runner.Stop() left the start of the child free, want it held until release")
	}
	release()

	got := map[string]int{}
	for key, c := range closers {
		got[key] = c.closed
	}
	if diff := cmp.Diff(map[string]int{parent: 1, child: 1, other: 0}, got); diff != "" {
		t.Fatalf("Runner.Stop() closed processes wrong result (-want +got) diff = %s", diff)
	}
}

func TestLookupsOfUnknownKeysFail(t *testing.T) {
	t.Parallel()
	r := &Runner{cfg: Config{Callers: fakeCallers{}}, pools: map[string]*procs{"users": {}}}
	ctx := context.Background()

	if _, err := r.Stop(ctx, "user:gone"); err == nil {
		t.Fatalf("Runner.Stop() of a key Callers can't describe error = nil, want an error")
	}
	if _, err := r.HasRoom(ctx, "user:gone"); err == nil {
		t.Fatalf("Runner.HasRoom() of a key Callers can't describe error = nil, want an error")
	}
	if _, _, err := r.HoldIdle(ctx, "user:gone"); err == nil {
		t.Fatalf("Runner.HoldIdle() of a key Callers can't describe error = nil, want an error")
	}
	if _, ok := r.StartedWith("user:gone"); ok {
		t.Fatalf("Runner.StartedWith() of a key no pool knows = true, want false")
	}
}

// meetingCloser is a process whose Close returns once all the processes of
// its meeting are closing, or fails after a minute.
type meetingCloser struct{ m *meeting }

type meeting struct {
	wg  sync.WaitGroup
	all chan struct{}
}

func newMeeting(n int) *meeting {
	m := &meeting{all: make(chan struct{})}
	m.wg.Add(n)
	go func() {
		m.wg.Wait()
		close(m.all)
	}()
	return m
}

func (c meetingCloser) Close() error {
	c.m.wg.Done()
	select {
	case <-c.m.all:
		return nil
	case <-time.After(time.Minute):
		return errors.New("closed while the other processes waited")
	}
}

func TestProcsStopClosesTheProcessesTogether(t *testing.T) {
	t.Parallel()
	u := &procs{max: testMax}
	m := newMeeting(testMax)
	var keys []string
	for i := range testMax {
		u.started(u.get(userKey(i)), meetingCloser{m: m}, nil)
		keys = append(keys, userKey(i))
	}

	release, err := u.stop(keys...)

	if err != nil {
		t.Fatalf("procs.stop() error = %v", err)
	}
	release()
}

// within fails t unless f returns within a minute.
func within(t *testing.T, name string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatalf("%s didn't return within a minute", name)
	}
}

func TestStopTakesRepeatedKeys(t *testing.T) {
	t.Parallel()
	const parent, child = "user:a", "user:a#c"
	tests := []struct {
		name string
		keys []string
	}{
		{name: "same key twice", keys: []string{parent, parent}},
		{name: "parent and child", keys: []string{parent, child}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := &Runner{
				cfg: Config{Callers: fakeCallers{envs: map[string]Environment{
					parent: {Pool: "users"},
					child:  {Pool: "users", Process: &ProcessOptions{Parent: parent}},
				}}},
				pools: map[string]*procs{"users": {}},
			}
			p := r.pools["users"]
			closers := map[string]*countingCloser{}
			for _, key := range []string{parent, child} {
				a := p.get(key)
				p.setParent(a, map[string]string{child: parent}[key])
				closers[key] = &countingCloser{}
				p.started(a, closers[key], nil)
			}

			within(t, "Runner.Stop()", func() {
				release, err := r.Stop(context.Background(), tc.keys...)
				if err != nil {
					t.Errorf("Runner.Stop() error = %v", err)
					return
				}
				release()
			})

			got := map[string]int{}
			for key, c := range closers {
				got[key] = c.closed
			}
			if diff := cmp.Diff(map[string]int{parent: 1, child: 1}, got); diff != "" {
				t.Fatalf("Runner.Stop() closed processes wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestProcsForgetIdleKeys(t *testing.T) {
	t.Parallel()
	key := userKey(0)
	tests := []struct {
		name string
		end  func(t *testing.T, u *procs, a *proc, proc io.Closer)
	}{
		{name: "process exited", end: func(_ *testing.T, u *procs, a *proc, proc io.Closer) { u.exited(a, proc) }},
		{name: "idle process closed", end: func(t *testing.T, u *procs, _ *proc, _ io.Closer) {
			if _, err := u.closeStale(key, func(any) bool { return true }); err != nil {
				t.Fatalf("procs.closeStale() error = %v", err)
			}
		}},
		{name: "process closed whatever its turns", end: func(t *testing.T, u *procs, _ *proc, _ io.Closer) {
			if _, err := u.closeIf(key, func(any) bool { return true }); err != nil {
				t.Fatalf("procs.closeIf() error = %v", err)
			}
		}},
		{name: "process stopped", end: func(t *testing.T, u *procs, _ *proc, _ io.Closer) {
			release, err := u.stop(key)
			if err != nil {
				t.Fatalf("procs.stop() error = %v", err)
			}
			release()
		}},
		{name: "turn ended after the process exited", end: func(_ *testing.T, u *procs, a *proc, proc io.Closer) {
			end := u.turn(key)
			u.exited(a, proc)
			end()
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			u := &procs{max: testMax}
			a := u.get(key)
			proc := &countingCloser{}
			u.started(a, proc, nil)

			tc.end(t, u, a, proc)

			if u.knows(key) {
				t.Fatalf("procs.knows(%q) after its process ended = true, want false", key)
			}
		})
	}
}

func TestProcsKeepHeldKeys(t *testing.T) {
	t.Parallel()
	u := &procs{max: testMax}
	key := userKey(0)
	release := u.holdIdle(key)
	if release == nil {
		t.Fatalf("procs.holdIdle() of an idle key = nil, want a release")
	}
	u.forget(key)
	if !u.knows(key) {
		release()
		t.Fatalf("procs.knows(%q) while its start is held = false, want true", key)
	}
	if again := u.holdIdle(key); again != nil {
		again()
		release()
		t.Fatalf("procs.holdIdle() of a held key returned a release, want nil")
	}
	release()
	if u.knows(key) {
		t.Fatalf("procs.knows(%q) after its hold ended = true, want false", key)
	}
}

func TestProcsAdmitDuringStopWaitsForRelease(t *testing.T) {
	t.Parallel()
	u := &procs{max: testMax}
	key := userKey(0)
	u.started(u.get(key), &countingCloser{}, nil)
	release, err := u.stop(key)
	if err != nil {
		t.Fatalf("procs.stop() error = %v", err)
	}
	admitted := make(chan func(), 1)
	go func() {
		end, err := u.admit(key, nil, nil, false)
		if err != nil {
			t.Errorf("procs.admit() error = %v", err)
		}
		admitted <- end
	}()

	if _, ok := u.stateOf(key); ok {
		t.Fatalf("procs.stateOf(%q) of a stopped process = true, want false", key)
	}
	release()
	var end func()
	within(t, "procs.admit()", func() { end = <-admitted })
	if end == nil {
		return
	}
	defer end()
	if u.waitIdle(context.Background(), key, 0) {
		t.Fatalf("procs.waitIdle(%q) during the admitted turn = true, want false", key)
	}
}
