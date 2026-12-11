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
	"fmt"
	"iter"
	"log/slog"
	"slices"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/a2aproject/a2a-serve/internal/agentrun"
	"github.com/a2aproject/a2a-serve/internal/question"
)

// replies returns inner wrapped in the executor that numbers the questions
// of the agent, refuses the replies that name another question or answer a
// permission with none of its options, and merges the chunks of streamed
// artifacts.
func replies(log *slog.Logger, inner func(a2asrv.AgentExecutor) a2asrv.AgentExecutor) func(a2asrv.AgentExecutor) a2asrv.AgentExecutor {
	return func(next a2asrv.AgentExecutor) a2asrv.AgentExecutor {
		next = &coalescing{next: next}
		if inner != nil {
			next = inner(next)
		}
		return &replyExecutor{next: next, log: log}
	}
}

type replyExecutor struct {
	next a2asrv.AgentExecutor
	log  *slog.Logger
}

var (
	_ a2asrv.AgentExecutor         = (*replyExecutor)(nil)
	_ a2asrv.AgentExecutionCleaner = (*replyExecutor)(nil)
)

func (e *replyExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	if note, ok := question.OtherQuestionNote(execCtx); ok {
		return reaskWith(question.Reask(execCtx, note))
	}
	// The agent takes a reply that isn't an answer as a new instruction,
	// and rejects the tool call without saying so.
	if q := question.FromStatus(statusOfStored(execCtx)); q != nil && q.Type == question.TypePermission && !answers(execCtx.Message, q) {
		return reaskWith(question.Reask(execCtx, fmt.Sprintf("I couldn't use the reply: it isn't one of the options, so the question still waits for an answer. Reply with one of: %s.\n", q.Replies())))
	}
	return func(yield func(a2a.Event, error) bool) {
		numbering := question.NewNumbering(execCtx.StoredTask)
		for ev, err := range e.next.Execute(ctx, execCtx) {
			if err == nil {
				numbered, nerr := numbering.Number(ev)
				if nerr != nil {
					e.log.Warn("numbering a question", "task", execCtx.TaskID, "error", nerr)
				} else {
					ev = numbered
				}
			}
			if !yield(ev, err) {
				return
			}
		}
	}
}

func (e *replyExecutor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return e.next.Cancel(ctx, execCtx)
}

func (e *replyExecutor) Cleanup(ctx context.Context, execCtx *a2asrv.ExecutorContext, result a2a.SendMessageResult, err error) {
	if c, ok := e.next.(a2asrv.AgentExecutionCleaner); ok {
		c.Cleanup(ctx, execCtx, result, err)
	}
}

func reaskWith(ev *a2a.TaskStatusUpdateEvent) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) { yield(ev, nil) }
}

func statusOfStored(execCtx *a2asrv.ExecutorContext) a2a.TaskStatus {
	if execCtx.StoredTask == nil || execCtx.Message == nil {
		return a2a.TaskStatus{}
	}
	return execCtx.StoredTask.Status
}

// answers reports whether a reply answers q: with one of its options, or
// with structured input, which the agent checks.
func answers(msg *a2a.Message, q *question.Question) bool {
	if _, ok := replyOption(msg, q); ok {
		return true
	}
	return slices.ContainsFunc(msg.Parts, func(p *a2a.Part) bool {
		meta, ok := structuredinput.GetPartMetadata(p)
		return ok && meta.Type == structuredinput.PartTypeStructuredInput
	})
}

// coalescing merges the chunks of an artifact that the agent streams, so
// that the task store saves the task once per batch of chunks.
type coalescing struct {
	next a2asrv.AgentExecutor
}

var (
	_ a2asrv.AgentExecutor         = (*coalescing)(nil)
	_ a2asrv.AgentExecutionCleaner = (*coalescing)(nil)
)

func (c *coalescing) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return agentrun.CoalesceArtifacts(c.next.Execute(ctx, execCtx), agentrun.CoalesceWindow)
}

func (c *coalescing) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return c.next.Cancel(ctx, execCtx)
}

func (c *coalescing) Cleanup(ctx context.Context, execCtx *a2asrv.ExecutorContext, result a2a.SendMessageResult, err error) {
	if cl, ok := c.next.(a2asrv.AgentExecutionCleaner); ok {
		cl.Cleanup(ctx, execCtx, result, err)
	}
}
