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

package hosttools

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
)

const (
	// maxApprovalContexts bounds the contexts whose tool approvals are tracked;
	// the oldest context is evicted first.
	maxApprovalContexts = 1000
	// maxApprovalsPerCtx bounds queued single-use or pending approvals per context.
	maxApprovalsPerCtx = 256
)

var emptyArgsDigest = sha256.Sum256([]byte("{}"))

type pendingApproval struct {
	toolName   string
	argsDigest [sha256.Size]byte
}

type onceApproval struct {
	callID     string
	argsDigest [sha256.Size]byte
}

type contextApprovals struct {
	// pending maps callID -> pendingApproval for calls waiting on user approval (decision "ask").
	pending map[string]pendingApproval
	// once maps toolName -> FIFO queue of single-use approved calls bound to their arguments.
	once map[string][]onceApproval
	// always maps toolName -> first callID approved with "always" for this context.
	always map[string]string
}

func newContextApprovals() *contextApprovals {
	return &contextApprovals{
		pending: map[string]pendingApproval{},
		once:    map[string][]onceApproval{},
		always:  map[string]string{},
	}
}

// Approvals tracks approved host MCP tool calls per A2A context so that
// [Proxy] lets tools/call through only for calls approved by hooks/beforeTool
// or by the caller, and attaches their call ID in [HeaderCall] and scope in
// [HeaderApproval].
type Approvals struct {
	prefix string

	mu       sync.Mutex
	contexts map[string]*contextApprovals
	order    []string
}

// NewApprovals returns an [Approvals] tracker for tools of the MCP server
// named server (such as "host").
func NewApprovals(server string) *Approvals {
	return &Approvals{
		prefix:   server + ".",
		contexts: map[string]*contextApprovals{},
	}
}

// HostTool extracts the tool name from an MCP tool string "<server>.<tool>"
// when it belongs to this tracker's server.
func (a *Approvals) HostTool(mcpTool string) (string, bool) {
	if a == nil || a.prefix == "." {
		return "", false
	}
	name, ok := strings.CutPrefix(mcpTool, a.prefix)
	return name, ok && name != ""
}

func (a *Approvals) entryLocked(contextID string) *contextApprovals {
	if e, ok := a.contexts[contextID]; ok {
		return e
	}
	for len(a.order) >= maxApprovalContexts {
		oldest := a.order[0]
		a.order = a.order[1:]
		delete(a.contexts, oldest)
	}
	e := newContextApprovals()
	a.contexts[contextID] = e
	a.order = append(a.order, contextID)
	return e
}

// AllowOnce grants one tools/call for toolName in contextID carrying callID
// when its arguments match input.
func (a *Approvals) AllowOnce(contextID, toolName, callID string, input any) {
	if a == nil || toolName == "" || callID == "" {
		return
	}
	digest, ok := argsDigest(input)
	if !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.entryLocked(contextID)
	q := e.once[toolName]
	if len(q) >= maxApprovalsPerCtx {
		q = slices.Delete(q, 0, 1)
	}
	e.once[toolName] = append(q, onceApproval{callID: callID, argsDigest: digest})
}

// AllowAlways grants tools/call for toolName in contextID for the rest of the
// context, preserving the first approving callID.
func (a *Approvals) AllowAlways(contextID, toolName, callID string) {
	if a == nil || toolName == "" || callID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.entryLocked(contextID)
	if _, exists := e.always[toolName]; !exists {
		if len(e.always) >= maxApprovalsPerCtx {
			return
		}
		e.always[toolName] = callID
	}
}

// Ask records a host tool call that hooks/beforeTool answered with "ask",
// waiting for the caller's reply.
func (a *Approvals) Ask(contextID, toolName, callID string, input any) {
	if a == nil || toolName == "" || callID == "" {
		return
	}
	digest, ok := argsDigest(input)
	if !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.entryLocked(contextID)
	if len(e.pending) >= maxApprovalsPerCtx {
		clear(e.pending)
	}
	e.pending[callID] = pendingApproval{toolName: toolName, argsDigest: digest}
}

// ResolveAsk records the caller's reply to a pending "ask" call identified by
// callID. When allow is true, always grants session-wide approval keeping the
// first callID; otherwise a single-use approval bound to the call's arguments
// is granted.
func (a *Approvals) ResolveAsk(contextID, callID string, allow, always bool) {
	if a == nil || callID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.contexts[contextID]
	if e == nil {
		return
	}
	p, ok := e.pending[callID]
	if !ok {
		return
	}
	delete(e.pending, callID)
	if !allow {
		return
	}
	if always {
		if _, exists := e.always[p.toolName]; !exists && len(e.always) < maxApprovalsPerCtx {
			e.always[p.toolName] = callID
		}
		return
	}
	q := e.once[p.toolName]
	if len(q) >= maxApprovalsPerCtx {
		q = slices.Delete(q, 0, 1)
	}
	e.once[p.toolName] = append(q, onceApproval{callID: callID, argsDigest: p.argsDigest})
}

// Consume claims an approval for toolName in contextID with the given
// arguments and returns its call ID and scope ([ApprovalOnce] or
// [ApprovalAlways]). Single-use approvals require matching canonical arguments
// and are removed on consumption; session-wide "always" approvals remain
// active and return their original approving call ID.
func (a *Approvals) Consume(contextID, toolName string, arguments any) (callID, scope string, ok bool) {
	if a == nil || toolName == "" {
		return "", "", false
	}
	digest, valid := argsDigest(arguments)
	if !valid {
		return "", "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.contexts[contextID]
	if e == nil {
		return "", "", false
	}
	if q := e.once[toolName]; len(q) > 0 {
		for i, entry := range q {
			if entry.argsDigest == digest {
				if len(q) == 1 {
					delete(e.once, toolName)
				} else {
					e.once[toolName] = slices.Delete(q, i, i+1)
				}
				return entry.callID, ApprovalOnce, true
			}
		}
	}
	if id, ok := e.always[toolName]; ok {
		return id, ApprovalAlways, true
	}
	return "", "", false
}

// ClearTurn forgets unused single-use and pending approvals for contextID once
// a turn ends without pausing for input, while keeping session-wide "always"
// approvals intact.
func (a *Approvals) ClearTurn(contextID string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.contexts[contextID]
	if e == nil {
		return
	}
	clear(e.once)
	clear(e.pending)
	if len(e.always) == 0 {
		delete(a.contexts, contextID)
		a.order = slices.DeleteFunc(a.order, func(id string) bool { return id == contextID })
	}
}

// Forget drops all approvals tracked for contextID.
func (a *Approvals) Forget(contextID string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.contexts[contextID]; !ok {
		return
	}
	delete(a.contexts, contextID)
	a.order = slices.DeleteFunc(a.order, func(id string) bool { return id == contextID })
}

// argsDigest returns a canonical SHA-256 digest of tool call arguments,
// normalizing nil, null, empty JSON, and empty objects to "{}".
func argsDigest(v any) ([sha256.Size]byte, bool) {
	var raw []byte
	switch x := v.(type) {
	case nil:
		return emptyArgsDigest, true
	case json.RawMessage:
		trimmed := bytes.TrimSpace(x)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return emptyArgsDigest, true
		}
		dup, err := hasDuplicateKeys(trimmed)
		if err != nil || dup {
			return [sha256.Size]byte{}, false
		}
		raw = trimmed
	default:
		var err error
		raw, err = json.Marshal(v)
		if err != nil {
			return [sha256.Size]byte{}, false
		}
		if bytes.Equal(raw, []byte("null")) {
			return emptyArgsDigest, true
		}
	}
	var normalized any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return [sha256.Size]byte{}, false
	}
	if normalized == nil {
		return emptyArgsDigest, true
	}
	canonical, err := json.Marshal(normalized)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(canonical), true
}

// hasDuplicateKeys reports whether any JSON object in data contains a repeated
// key, preventing parser-differential attacks between the proxy and the host.
func hasDuplicateKeys(data []byte) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	type frame struct {
		isObj     bool
		expectKey bool
		keys      map[string]struct{}
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.isObj {
				if delim, ok := tok.(json.Delim); ok && delim == '}' {
					stack = stack[:len(stack)-1]
					continue
				}
				if top.expectKey {
					key, ok := tok.(string)
					if !ok {
						return false, errors.New("expected JSON object key")
					}
					if _, dup := top.keys[key]; dup {
						return true, nil
					}
					top.keys[key] = struct{}{}
					top.expectKey = false
					continue
				}
				top.expectKey = true
			} else if delim, ok := tok.(json.Delim); ok && delim == ']' {
				stack = stack[:len(stack)-1]
				continue
			}
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{':
				stack = append(stack, frame{isObj: true, expectKey: true, keys: map[string]struct{}{}})
			case '[':
				stack = append(stack, frame{isObj: false})
			}
		}
	}
}
