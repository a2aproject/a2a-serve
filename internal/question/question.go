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

// Package question reads and writes the questions an agent asks while
// working: permission requests and forms, asked as structured input
// requests in input-required status messages, and the answers to them.
package question

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
	"github.com/a2aproject/a2a-go/v2/integrations/executor/a2aacp"
)

// Question types.
const (
	TypePermission = "permission"
	TypeForm       = "form"
)

// Question is a question from an input-required status message.
type Question struct {
	// ID is the ID of the structured input request.
	ID      string
	Type    string
	Title   string
	Options []Option
	// Kind is the ACP tool kind of a permission, if its message tells, and
	// ToolCallID, ToolTitle and ToolInput the ID, title and raw input of its
	// tool call.
	Kind       string
	ToolCallID string
	ToolTitle  string
	ToolInput  any
	// Text is the text of the status message.
	Text string
	// Rule is what the always option of a permission allows, when the
	// server wrote its options.
	Rule string
	// AgentOptions map the server's options to the agent's.
	AgentOptions map[string]string
	// Seq is the number of the question in its task, or 0 for a question
	// without one, such as one asked before questions had numbers.
	Seq int
	// Data is the question as stored in records: id, type, title, options
	// and seq.
	Data map[string]any
}

// Option is an answer to a question.
type Option struct {
	ID    string
	Label string
}

// FromStatus returns the question of an input-required status, or nil.
func FromStatus(st a2a.TaskStatus) *Question {
	if st.State != a2a.TaskStateInputRequired || st.Message == nil {
		return nil
	}
	return FromMessage(st.Message)
}

// FromMessage returns the question of a status message, or nil if it has no
// structured input request with options to choose from, as a2aacp asks.
func FromMessage(msg *a2a.Message) *Question {
	req, err := structuredinput.ParseRequest(msg)
	if err != nil {
		slog.Warn("reading the input request of a message", "error", err)
		return nil
	}
	if req == nil || req.Schema == nil || req.Schema.Properties["option"] == nil {
		return nil
	}
	typ := TypePermission
	if req.Schema.Properties["content"] != nil {
		typ = TypeForm
	}
	var options []any
	for _, o := range req.Schema.Properties["option"].OneOf {
		if o.Const == nil {
			continue
		}
		if id, ok := (*o.Const).(string); ok {
			options = append(options, map[string]any{"id": id, "label": o.Title})
		}
	}
	data := map[string]any{"id": req.ID, "type": typ, "title": req.Schema.Title, "options": options}
	if rule, ok := msg.Metadata[ruleKey].(string); ok && rule != "" {
		data["rule"] = rule
	}
	if s := req.Schema.Properties[seqField]; s != nil && s.Const != nil {
		if seq, ok := seqOf(*s.Const); ok && seq > 0 {
			data[seqField] = seq
		}
	}
	q := FromData(data)
	if m, ok := msg.Metadata[agentOptionsKey].(map[string]any); ok {
		q.AgentOptions = map[string]string{}
		for k, v := range m {
			if id, ok := v.(string); ok {
				q.AgentOptions[k] = id
			}
		}
	}
	var texts []string
	for _, p := range msg.Parts {
		if t := p.Text(); t != "" {
			texts = append(texts, t)
		}
		if data, ok := p.Data().(map[string]any); ok {
			tool, _ := data["toolCall"].(map[string]any)
			if kind, ok := tool["kind"].(string); ok {
				q.Kind = kind
				q.ToolCallID, _ = tool["id"].(string)
				q.ToolTitle, _ = tool["title"].(string)
				q.ToolInput = tool["input"]
			}
		}
	}
	q.Text = strings.Join(texts, "\n")
	return q
}

// FromData rebuilds a question from its Data, as stored with its text.
func FromData(data map[string]any) *Question {
	q := &Question{Data: data}
	q.Text, _ = data["text"].(string)
	q.ID, _ = data["id"].(string)
	q.Type, _ = data["type"].(string)
	q.Title, _ = data["title"].(string)
	q.Rule, _ = data["rule"].(string)
	q.Seq, _ = seqOf(data[seqField])
	opts, _ := data["options"].([]any)
	for _, o := range opts {
		m, _ := o.(map[string]any)
		id, _ := m["id"].(string)
		label, _ := m["label"].(string)
		if label == "" {
			label = id
		}
		if id != "" {
			q.Options = append(q.Options, Option{ID: id, Label: label})
		}
	}
	return q
}

// Labels returns the button labels of the question.
func (q *Question) Labels() []string {
	out := make([]string, len(q.Options))
	for i, o := range q.Options {
		out[i] = o.Label
	}
	return out
}

// hiddenWarning heads the text of a question in which Display escaped
// hidden characters.
const hiddenWarning = "⚠ This request has hidden formatting characters, shown as [U+XXXX].\n"

// Display is the text shown for the question: its message, or its title.
// Characters that can make a command look like other text are escaped, and
// a warning line is added.
func (q *Question) Display() string {
	text := q.Text
	if text == "" {
		text = q.Title
	}
	if !strings.ContainsFunc(text, hidden) {
		return text
	}
	var b strings.Builder
	b.WriteString(hiddenWarning)
	for _, r := range text {
		if hidden(r) {
			fmt.Fprintf(&b, "[U+%04X]", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// hidden reports whether r is a bidi embedding, override or isolate
// control, or a zero-width space. Joiners, which emoji sequences use, and
// directional marks are shown as they are.
func hidden(r rune) bool {
	switch {
	case r >= '\u202A' && r <= '\u202E', r >= '\u2066' && r <= '\u2069':
		return true
	}
	return r == '\u200B' || r == '\u2060' || r == '\uFEFF'
}

// Match maps a typed reply to an option, accepting option IDs and labels
// and the words of an email approval. It accepts every word a2aacp does.
func (q *Question) Match(text string) (Option, bool) {
	reply := strings.ToLower(strings.Trim(strings.TrimSpace(text), ".!\"'`"))
	for _, o := range q.Options {
		if reply == strings.ToLower(o.ID) || reply == strings.ToLower(o.Label) {
			return o, true
		}
	}
	var id string
	switch reply {
	case "approve", "approved", "yes", "y", "ok", "allow", "lgtm":
		id = a2aacp.OptionOnce
	case "always", "always allow", "allow always":
		id = a2aacp.OptionAlways
	case "deny", "denied", "no", "n", "reject", "decline":
		id = a2aacp.OptionReject
	}
	for _, o := range q.Options {
		if o.ID == id {
			return o, true
		}
	}
	return Option{}, false
}

// Words lists the replies Match accepts, for messengers without buttons.
func (q *Question) Words() string {
	var words []string
	for _, o := range q.Options {
		switch o.ID {
		case a2aacp.OptionOnce:
			words = append(words, "approve")
		case a2aacp.OptionAlways:
			if q.Rule == "" {
				words = append(words, "always")
			} else {
				words = append(words, alwaysReply("always", q.Rule))
			}
		case a2aacp.OptionReject:
			words = append(words, "deny")
		default:
			words = append(words, o.ID)
		}
	}
	return strings.Join(words, ", ")
}

// Replies lists the option IDs that answer q, as its text does: the always
// option with the rule it allows.
func (q *Question) Replies() string {
	ids := make([]string, len(q.Options))
	for i, o := range q.Options {
		ids[i] = o.ID
		if o.ID == a2aacp.OptionAlways && q.Rule != "" {
			ids[i] = alwaysReply(o.ID, q.Rule)
		}
	}
	return strings.Join(ids, ", ")
}

// answer is the structured input that answers a question: the option and
// the number of the question, if it has one.
type answer struct {
	Option string `json:"option"`
	Seq    int    `json:"seq,omitempty"`
}

// AnswerMessage is the reply which selects an option of q, as structured
// input. A non-empty shown goes before it as text, which the history of
// the task shows in place of the structured input.
func AnswerMessage(taskID a2a.TaskID, contextID string, q *Question, option, shown string) (*a2a.Message, error) {
	part, err := structuredinput.NewResponsePart(q.ID, answer{Option: option, Seq: q.Seq})
	if err != nil {
		return nil, fmt.Errorf("building the answer: %w", err)
	}
	parts := []*a2a.Part{part}
	if shown != "" {
		parts = []*a2a.Part{a2a.NewTextPart(shown), part}
	}
	msg := a2a.NewMessage(a2a.MessageRoleUser, parts...)
	msg.TaskID, msg.ContextID = taskID, contextID
	return msg, nil
}

// ShownAnswer words the answer option of who for the history of a task.
func ShownAnswer(option Option, who string) string {
	label := option.Label
	if label == "" {
		label = option.ID
	}
	return label + " by " + who
}
