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

type pendingApproval struct {
	tool   string
	taskID string
}

type onceApproval struct {
	callID string
	taskID string
}

type contextApprovals struct {
	// pending maps callID -> tool & task for calls waiting on user approval (decision "ask").
	pending map[string]pendingApproval
	// once maps toolName -> FIFO queue of single-use approved calls.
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

// AllowOnce grants one tools/call for toolName in contextID carrying callID.
func (a *Approvals) AllowOnce(contextID, taskID, toolName, callID string) {
	if a == nil || toolName == "" || callID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.entryLocked(contextID)
	q := e.once[toolName]
	if len(q) >= maxApprovalsPerCtx {
		q = q[1:]
	}
	e.once[toolName] = append(q, onceApproval{callID: callID, taskID: taskID})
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
func (a *Approvals) Ask(contextID, taskID, toolName, callID string) {
	if a == nil || toolName == "" || callID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.entryLocked(contextID)
	if len(e.pending) >= maxApprovalsPerCtx {
		clear(e.pending)
	}
	e.pending[callID] = pendingApproval{tool: toolName, taskID: taskID}
}

// ResolveAsk records the caller's reply to a pending "ask" call identified by
// callID. When allow is true, always grants session-wide approval keeping the
// first callID; otherwise a single-use approval is granted.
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
		if _, exists := e.always[p.tool]; !exists && len(e.always) < maxApprovalsPerCtx {
			e.always[p.tool] = callID
		}
		return
	}
	q := e.once[p.tool]
	if len(q) >= maxApprovalsPerCtx {
		q = q[1:]
	}
	e.once[p.tool] = append(q, onceApproval{callID: callID, taskID: p.taskID})
}

// Consume claims an approval for toolName in contextID and returns its call ID
// and scope ([ApprovalOnce] or [ApprovalAlways]). Single-use approvals are
// removed on consumption; session-wide "always" approvals remain active and
// return their original approving call ID.
func (a *Approvals) Consume(contextID, toolName string) (callID, scope string, ok bool) {
	if a == nil || toolName == "" {
		return "", "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.contexts[contextID]
	if e == nil {
		return "", "", false
	}
	if q := e.once[toolName]; len(q) > 0 {
		id := q[0].callID
		if len(q) == 1 {
			delete(e.once, toolName)
		} else {
			e.once[toolName] = q[1:]
		}
		return id, ApprovalOnce, true
	}
	if id, ok := e.always[toolName]; ok {
		return id, ApprovalAlways, true
	}
	return "", "", false
}

// ClearTurn forgets unused single-use and pending approvals for taskID in
// contextID once a turn ends without pausing for input, while keeping
// session-wide "always" approvals and other tasks' approvals intact. An empty
// taskID clears all single-use and pending approvals for contextID.
func (a *Approvals) ClearTurn(contextID, taskID string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.contexts[contextID]
	if e == nil {
		return
	}
	if taskID == "" {
		clear(e.once)
		clear(e.pending)
	} else {
		for callID, p := range e.pending {
			if p.taskID == taskID {
				delete(e.pending, callID)
			}
		}
		for tool, q := range e.once {
			q = slices.DeleteFunc(q, func(o onceApproval) bool { return o.taskID == taskID })
			if len(q) == 0 {
				delete(e.once, tool)
			} else {
				e.once[tool] = q
			}
		}
	}
	if len(e.once) == 0 && len(e.pending) == 0 && len(e.always) == 0 {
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
