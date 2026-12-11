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
	"iter"
	"log/slog"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/a2aproject/a2a-serve/internal/question"
)

func TestRepliesToTheAgentsQuestions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		reply     *a2a.Part
		wantAgent bool
		wantNote  string
	}{
		{name: "typed option", reply: a2a.NewTextPart("approve"), wantAgent: true},
		{name: "data part", reply: a2a.NewDataPart(map[string]any{"option": "once", "seq": 2}), wantAgent: true},
		{name: "earlier question", reply: a2a.NewDataPart(map[string]any{"option": "once", "seq": 1}), wantNote: "which was already answered"},
		{name: "later question", reply: a2a.NewDataPart(map[string]any{"option": "once", "seq": 3}), wantNote: "which the task hasn't asked"},
		{name: "no option", reply: a2a.NewTextPart("do something else"), wantNote: "it isn't one of the options"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reached := false
			exec := replies(slog.New(slog.DiscardHandler), nil)(fakeApprovalExecutor{
				onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
					reached = true
					return func(yield func(a2a.Event, error) bool) {
						yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
					}
				},
			})
			execCtx := &a2asrv.ExecutorContext{
				TaskID:     "task-1",
				ContextID:  "ctx-1",
				StoredTask: permissionTask(t, "call-2", 2),
				Message:    a2a.NewMessage(a2a.MessageRoleUser, tc.reply),
			}
			var events []a2a.Event
			for ev, err := range exec.Execute(t.Context(), execCtx) {
				if err != nil {
					t.Fatalf("Execute() error = %v", err)
				}
				events = append(events, ev)
			}
			if reached != tc.wantAgent {
				t.Fatalf("Execute() reached the agent = %t, want %t", reached, tc.wantAgent)
			}
			if tc.wantAgent {
				return
			}
			st, ok := statusOf(events[0])
			if len(events) != 1 || !ok || st.State != a2a.TaskStateInputRequired || !strings.Contains(partsText(st.Message.Parts), tc.wantNote) {
				t.Fatalf("Execute() = %v, want the question asked again after %q", events, tc.wantNote)
			}
			if q := question.FromStatus(st); q == nil || q.ID != "call-2" || q.Seq != 2 {
				t.Fatalf("question asked again = %+v, want call-2 numbered 2", q)
			}
		})
	}
}

func TestRepliesNumberTheAgentsQuestions(t *testing.T) {
	t.Parallel()
	asked := permissionTask(t, "call-1", 0).Status.Message
	exec := replies(slog.New(slog.DiscardHandler), nil)(fakeApprovalExecutor{
		onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
			return func(yield func(a2a.Event, error) bool) {
				yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, asked), nil)
			}
		},
	})
	execCtx := &a2asrv.ExecutorContext{TaskID: "task-1", ContextID: "ctx-1", Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("deploy"))}
	var got *question.Question
	for ev, err := range exec.Execute(t.Context(), execCtx) {
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if st, ok := statusOf(ev); ok {
			got = question.FromStatus(st)
		}
	}
	if got == nil || got.Seq != 1 {
		t.Fatalf("Execute() asked %+v, want question 1", got)
	}
}

func TestRepliesCoalesceArtifactChunks(t *testing.T) {
	t.Parallel()
	exec := replies(slog.New(slog.DiscardHandler), nil)(fakeApprovalExecutor{
		onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
			return func(yield func(a2a.Event, error) bool) {
				for i, text := range []string{"a", "b", "c"} {
					ev := a2a.NewArtifactUpdateEvent(execCtx, "out", a2a.NewTextPart(text))
					ev.Append = i > 0
					if !yield(ev, nil) {
						return
					}
				}
				yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
			}
		},
	})
	execCtx := &a2asrv.ExecutorContext{TaskID: "task-1", ContextID: "ctx-1", Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("go"))}
	artifacts := 0
	for ev, err := range exec.Execute(t.Context(), execCtx) {
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if _, ok := ev.(*a2a.TaskArtifactUpdateEvent); ok {
			artifacts++
		}
	}
	if artifacts != 1 {
		t.Fatalf("Execute() sent %d artifact events, want 1", artifacts)
	}
}
