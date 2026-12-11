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

package agentsrv

import (
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/a2aproject/a2a-serve/internal/a2atext"
	"github.com/a2aproject/a2a-serve/internal/question"
)

// refusedReplyKey is the part metadata which holds the note that leads the
// text of a status message that refuses a reply to its question.
const refusedReplyKey = "a2a-serve/refused-reply"

// maxQuotedReply limits how much of a refused reply its note repeats.
const maxQuotedReply = 60

// pendingApproval returns the permission question a stored task waits on.
func pendingApproval(task *a2a.Task) *question.Question {
	if task == nil {
		return nil
	}
	q := question.FromStatus(task.Status)
	if q == nil || q.Type != question.TypePermission {
		return nil
	}
	return q
}

// answersQuestion reports whether a reply answers q: with structured input,
// which the agent checks, or with typed words for one of its options.
func answersQuestion(msg *a2a.Message, q *question.Question) bool {
	if _, ok := replyOption(msg, q); ok {
		return true
	}
	return msg != nil && slices.ContainsFunc(msg.Parts, func(p *a2a.Part) bool {
		meta, ok := structuredinput.GetPartMetadata(p)
		return ok && meta.Type == structuredinput.PartTypeStructuredInput
	})
}

// refuseReply asks the question of the stored task again, after a note that
// the reply chose none of its options. The question keeps waiting.
func refuseReply(execCtx *a2asrv.ExecutorContext, q *question.Question) iter.Seq2[a2a.Event, error] {
	return askAgain(refusal(execCtx, q))
}

// askAgain answers a reply with ev, which asks the question of the stored
// task again.
func askAgain(ev *a2a.TaskStatusUpdateEvent) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(ev, nil)
	}
}

// refusal is the status update of refuseReply.
func refusal(execCtx *a2asrv.ExecutorContext, q *question.Question) *a2a.TaskStatusUpdateEvent {
	replies := q.Replies()
	// A misheard transcript could approve a tool call, so voice notes aren't
	// transcribed for these questions.
	if audioParts(execCtx.Message) > 0 {
		return reask(execCtx, fmt.Sprintf("A voice note can't answer this question, so it still waits for an answer. Reply with one of: %s.\n", replies))
	}
	reply, ok := replyText(execCtx.Message)
	if !ok {
		return reask(execCtx, fmt.Sprintf("I couldn't use the reply: its data has no \"option\" field, so the question still waits for an answer. Reply with one of: %s.\n", replies))
	}
	quoted := []rune(reply)
	if len(quoted) > maxQuotedReply {
		quoted = append(quoted[:maxQuotedReply], '…')
	}
	return reask(execCtx, fmt.Sprintf("I couldn't use the reply %q: it isn't one of the options, so the question still waits for an answer. Reply with one of: %s.\n", string(quoted), replies))
}

// otherQuestionNote returns the note that refuses a reply to the question
// the stored task asks, when the reply names another question: one the
// task asked before, one it hasn't asked, or one of another ID.
func otherQuestionNote(execCtx *a2asrv.ExecutorContext) (string, bool) {
	if execCtx.StoredTask == nil {
		return "", false
	}
	q := question.FromStatus(execCtx.StoredTask.Status)
	if q == nil {
		return "", false
	}
	ref := question.ReplyRef(execCtx.Message)
	replies := "Reply with one of: " + q.Replies() + ".\n"
	switch q.Check(ref) {
	case question.Earlier:
		return fmt.Sprintf("I couldn't use the reply: it answers question %d of this task, which was already answered. This is question %d, and it still waits for an answer. %s", ref.Seq, q.Seq, replies), true
	case question.Later:
		return fmt.Sprintf("I couldn't use the reply: it answers question %d of this task, which the task hasn't asked. This is question %d, and it still waits for an answer. %s", ref.Seq, q.Seq, replies), true
	case question.Other:
		return "I couldn't use the reply: it answers another question, so this question still waits for an answer. " + replies, true
	case question.BadSeq:
		return "I couldn't use the reply: its \"seq\" isn't a question number, so the question still waits for an answer. " + replies, true
	}
	return "", false
}

// replyText is what a refusal quotes of a reply: its text, or else the
// options of its data parts. It reports false for a reply of data
// without an option.
func replyText(msg *a2a.Message) (string, bool) {
	if text := strings.TrimSpace(a2atext.Message(msg)); text != "" || msg == nil {
		return text, true
	}
	var options []string
	data := false
	for _, p := range msg.Parts {
		if id, ok := dataOption(p); ok {
			options = append(options, id)
		}
		data = data || p.Data() != nil
	}
	if len(options) == 0 && data {
		return "", false
	}
	return strings.Join(options, " "), true
}

// reask is the status update that asks the question of the stored task
// again, after a note.
func reask(execCtx *a2asrv.ExecutorContext, text string) *a2a.TaskStatusUpdateEvent {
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

// askedBefore reports whether the stored task already asked q, as when a
// reply was refused and the question asked again.
func askedBefore(stored *a2a.Task, q *question.Question) bool {
	if stored == nil {
		return false
	}
	prev := question.FromStatus(stored.Status)
	return prev != nil && prev.ID == q.ID
}
