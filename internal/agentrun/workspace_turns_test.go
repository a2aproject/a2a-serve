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
	"log/slog"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/integrations/executor/a2aacp"
	"github.com/google/go-cmp/cmp"
)

const turnsKey = "user:a"

func newTestWorkspaceTurns() *workspaceTurns {
	keyOf := func(context.Context, string) (string, error) { return turnsKey, nil }
	return newWorkspaceTurns(keyOf, nil, func() *slog.Logger { return slog.New(slog.DiscardHandler) })
}

// hookLog records the turn hooks of attachments by name.
type hookLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *hookLog) attachment(name string, beforeErr error) Attachment {
	record := func(call string, err error) func(context.Context) error {
		return func(context.Context) error {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.calls = append(l.calls, call)
			return err
		}
	}
	return Attachment{BeforeTurn: record(name+" before", beforeErr), AfterTurn: record(name+" after", nil)}
}

func (l *hookLog) got() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

func noTurn(context.Context, *a2asrv.ExecutorContext) func() { return nil }

func noSessionParams(called *bool) func(context.Context, *a2asrv.ExecutorContext) (a2aacp.SessionParams, error) {
	return func(context.Context, *a2asrv.ExecutorContext) (a2aacp.SessionParams, error) {
		*called = true
		return a2aacp.SessionParams{}, nil
	}
}

func TestWorkspaceTurnsFailTheFirstTurnOfAProcessWhoseBeforeTurnFails(t *testing.T) {
	t.Parallel()
	w := newTestWorkspaceTurns()
	execCtx := &a2asrv.ExecutorContext{TaskID: "task", ContextID: "ctx", Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))}
	if _, err := w.prompt(nil)(t.Context(), execCtx); err != nil {
		t.Fatalf("workspaceTurns.prompt() error = %v", err)
	}
	var log hookLog
	syncErr := errors.New("sync failed")
	detach := w.attach(turnsKey, log.attachment("first", syncErr))
	defer detach()

	var called bool
	_, err := w.session(noSessionParams(&called))(t.Context(), execCtx)

	if !errors.Is(err, syncErr) {
		t.Fatalf("workspaceTurns.session() error = %v, want %v", err, syncErr)
	}
	if called {
		t.Fatalf("workspaceTurns.session() asked for the session params after BeforeTurn failed")
	}
	next := &a2asrv.ExecutorContext{TaskID: "next", ContextID: "ctx"}
	within(t, "the BeforeTurn of the next task", func() {
		if _, err := w.session(noSessionParams(&called))(t.Context(), next); !errors.Is(err, syncErr) {
			t.Errorf("workspaceTurns.session() of the next task error = %v, want %v", err, syncErr)
		}
	})
}

func TestWorkspaceTurnsRunTheHooksOfTheProcessARetryStarts(t *testing.T) {
	t.Parallel()
	w := newTestWorkspaceTurns()
	var log hookLog
	detachOld := w.attach(turnsKey, log.attachment("old", nil))
	execCtx := &a2asrv.ExecutorContext{TaskID: "task", ContextID: "ctx", Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))}
	if _, err := w.prompt(nil)(t.Context(), execCtx); err != nil {
		t.Fatalf("workspaceTurns.prompt() error = %v", err)
	}
	detachOld()
	detach := w.attach(turnsKey, log.attachment("new", nil))
	defer detach()

	var called bool
	if _, err := w.session(noSessionParams(&called))(t.Context(), execCtx); err != nil {
		t.Fatalf("workspaceTurns.session() error = %v", err)
	}
	end := w.turn(noTurn)(t.Context(), execCtx)
	end()

	if diff := cmp.Diff([]string{"old before", "new before", "new after"}, log.got()); diff != "" {
		t.Fatalf("turn hooks run wrong result (-want +got) diff = %s", diff)
	}
	if !called {
		t.Fatalf("workspaceTurns.session() didn't ask for the session params")
	}
}

func TestWorkspaceTurnsSessionOfAProcessWithTheSameHooks(t *testing.T) {
	t.Parallel()
	w := newTestWorkspaceTurns()
	var log hookLog
	detach := w.attach(turnsKey, log.attachment("a", nil))
	defer detach()
	execCtx := &a2asrv.ExecutorContext{TaskID: "task", ContextID: "ctx", Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))}
	if _, err := w.prompt(nil)(t.Context(), execCtx); err != nil {
		t.Fatalf("workspaceTurns.prompt() error = %v", err)
	}

	var called bool
	within(t, "workspaceTurns.session()", func() {
		if _, err := w.session(noSessionParams(&called))(t.Context(), execCtx); err != nil {
			t.Errorf("workspaceTurns.session() error = %v", err)
		}
	})
	w.turn(noTurn)(t.Context(), execCtx)()

	if diff := cmp.Diff([]string{"a before", "a after"}, log.got()); diff != "" {
		t.Fatalf("turn hooks run wrong result (-want +got) diff = %s", diff)
	}
}
