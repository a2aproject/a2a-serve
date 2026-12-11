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

package question

import (
	"fmt"
	"maps"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// refusedReplyKey is the part metadata which holds the note that leads the
// text of a status message that refuses a reply to its question.
const refusedReplyKey = "a2a-serve/refused-reply"

// OtherQuestionNote returns the note that refuses a reply to the question
// the stored task asks, when the reply names another question: one the
// task asked before, one it hasn't asked, or one of another ID.
func OtherQuestionNote(execCtx *a2asrv.ExecutorContext) (string, bool) {
	if execCtx.StoredTask == nil {
		return "", false
	}
	q := FromStatus(execCtx.StoredTask.Status)
	if q == nil {
		return "", false
	}
	ref := ReplyRef(execCtx.Message)
	replies := "Reply with one of: " + q.Replies() + ".\n"
	switch q.Check(ref) {
	case Earlier:
		return fmt.Sprintf("I couldn't use the reply: it answers question %d of this task, which was already answered. This is question %d, and it still waits for an answer. %s", ref.Seq, q.Seq, replies), true
	case Later:
		return fmt.Sprintf("I couldn't use the reply: it answers question %d of this task, which the task hasn't asked. This is question %d, and it still waits for an answer. %s", ref.Seq, q.Seq, replies), true
	case Other:
		return "I couldn't use the reply: it answers another question, so this question still waits for an answer. " + replies, true
	case BadSeq:
		return "I couldn't use the reply: its \"seq\" isn't a question number, so the question still waits for an answer. " + replies, true
	}
	return "", false
}

// Reask is the status update that asks the question of the stored task
// again, after a note.
func Reask(execCtx *a2asrv.ExecutorContext, text string) *a2a.TaskStatusUpdateEvent {
	asked := execCtx.StoredTask.Status.Message
	var parts []*a2a.Part
	noted := false
	for _, p := range asked.Parts {
		// A note in a part of its own, as for a question without text.
		if refused, _ := p.Metadata[refusedReplyKey].(bool); refused {
			continue
		}
		t := p.Text()
		if t == "" || noted {
			parts = append(parts, p)
			continue
		}
		// The note leads the first text part, so that clients which join
		// parts with spaces don't start the question with one.
		if prev, ok := p.Metadata[refusedReplyKey].(string); ok {
			t = strings.TrimPrefix(t, prev)
		}
		c := *p
		c.Content = a2a.Text(text + t)
		c.Metadata = maps.Clone(p.Metadata)
		if c.Metadata == nil {
			c.Metadata = map[string]any{}
		}
		c.Metadata[refusedReplyKey] = text
		parts, noted = append(parts, &c), true
	}
	if !noted {
		note := a2a.NewTextPart(text)
		note.Metadata = map[string]any{refusedReplyKey: true}
		parts = append([]*a2a.Part{note}, parts...)
	}
	ask := a2a.NewMessage(a2a.MessageRoleAgent, parts...)
	ask.TaskID, ask.ContextID, ask.Metadata, ask.Extensions = execCtx.TaskID, execCtx.ContextID, asked.Metadata, asked.Extensions
	return a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, ask)
}
