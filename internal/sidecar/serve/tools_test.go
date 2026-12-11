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
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/google/go-cmp/cmp"
	"github.com/google/jsonschema-go/jsonschema"

	"github.com/a2aproject/a2a-serve/core/egress"
	"github.com/a2aproject/a2a-serve/internal/sidecar/hosttools"
)

func TestToolsRouterKeepsTheToolsHostFromTheRouterItWraps(t *testing.T) {
	t.Parallel()
	ep, err := hosttools.Parse("unix:///run/host/tools.sock")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := egress.NewProxyRouter(egress.ProxyConfig{URL: "unix:///run/host/egress.sock"})
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	next := egress.RouterFunc(func(_ context.Context, f egress.Flow) (egress.Route, error) {
		seen = append(seen, f.Host)
		return egress.Direct(), nil
	})
	tools := &hostTools{ep: ep, proxy: ep.Proxy()}
	noTask := func(string) string { return "" }
	r := tools.router(next, noTask)
	for _, f := range []egress.Flow{{Key: "c1", Host: ToolsHost, Port: 80}, {Key: "c1", Host: ToolsHost, Port: 443}, {Key: "c1", Host: "api.anthropic.com", Port: 443}} {
		if _, err := r.Route(t.Context(), f); err != nil {
			t.Fatalf("Router.Route(%s:%d) error = %v", f.Host, f.Port, err)
		}
	}
	if diff := cmp.Diff([]string{"api.anthropic.com"}, seen); diff != "" {
		t.Fatalf("hosts that reached the wrapped router wrong result (-want +got) diff = %s", diff)
	}
	if _, ok := tools.router(proxy, noTask).(egress.InterceptHosts); ok {
		t.Fatal("tools router of the egress proxy implements InterceptHosts, want the proxy's unconstrained CA kept")
	}
	policy, err := egress.Policy{}.Router(egress.Header{Host: "api.example.com", Name: "Authorization", Value: "Bearer k"})
	if err != nil {
		t.Fatal(err)
	}
	ih, ok := tools.router(policy, noTask).(egress.InterceptHosts)
	if !ok {
		t.Fatal("tools router of the policy doesn't implement InterceptHosts, want the policy's hosts")
	}
	if diff := cmp.Diff(policy.(egress.InterceptHosts).Hosts(), ih.Hosts()); diff != "" {
		t.Fatalf("Hosts() wrong result (-want +got) diff = %s", diff)
	}
}

type fakeApprovalExecutor struct {
	onExecute func(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error]
}

func (f fakeApprovalExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return f.onExecute(ctx, execCtx)
}

func (fakeApprovalExecutor) Cancel(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(func(a2a.Event, error) bool) {}
}

// permissionTask returns a task that asks permission for the tool call
// callID, numbered seq unless 0.
func permissionTask(t *testing.T, callID string, seq int) *a2a.Task {
	t.Helper()
	props := map[string]*jsonschema.Schema{"option": {
		Type: "string",
		OneOf: []*jsonschema.Schema{
			{Const: jsonschema.Ptr[any]("once"), Title: "Allow once"},
			{Const: jsonschema.Ptr[any]("always"), Title: "Always allow"},
			{Const: jsonschema.Ptr[any]("reject"), Title: "Reject"},
		},
	}}
	if seq > 0 {
		props["seq"] = &jsonschema.Schema{Type: "integer", Const: jsonschema.Ptr[any](seq)}
	}
	schemaPart, err := structuredinput.NewSchemaPart(callID, &jsonschema.Schema{
		Type:       "object",
		Title:      "host_deploy_service",
		Properties: props,
		Required:   []string{"option"},
	})
	if err != nil {
		t.Fatalf("structuredinput.NewSchemaPart() error = %v", err)
	}
	data := a2a.NewDataPart(map[string]any{"toolCall": map[string]any{"id": callID, "title": "host_deploy_service", "kind": "other"}})
	return &a2a.Task{
		ID:        "task-1",
		ContextID: "ctx-1",
		Status: a2a.TaskStatus{
			State:   a2a.TaskStateInputRequired,
			Message: a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("Permission required"), data, schemaPart),
		},
	}
}

func TestToolsMiddlewareResolvesUserApprovals(t *testing.T) {
	t.Parallel()

	t.Run("plain text once", func(t *testing.T) {
		t.Parallel()
		approvals := hosttools.NewApprovals(ToolsServer)
		approvals.Ask("ctx-1", "task-1", "deploy_service", "call-once")
		ht := &hostTools{approvals: approvals}
		var consumedID, consumedScope string
		var consumedOK bool
		exec := ht.middleware(nil)(fakeApprovalExecutor{
			onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
				return func(yield func(a2a.Event, error) bool) {
					consumedID, consumedScope, consumedOK = approvals.Consume("ctx-1", "deploy_service")
					yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
				}
			},
		})
		execCtx := &a2asrv.ExecutorContext{
			TaskID:     "task-1",
			ContextID:  "ctx-1",
			StoredTask: permissionTask(t, "call-once", 0),
			Message:    a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("once")),
		}
		for _, err := range exec.Execute(t.Context(), execCtx) {
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
		}
		if !consumedOK || consumedID != "call-once" || consumedScope != hosttools.ApprovalOnce {
			t.Fatalf("Approvals.Consume() = (%q, %q, %v), want (%q, %q, true)", consumedID, consumedScope, consumedOK, "call-once", hosttools.ApprovalOnce)
		}
		if id, scope, ok := approvals.Consume("ctx-1", "deploy_service"); ok {
			t.Fatalf("Approvals.Consume() after turn = (%q, %q, true), want false", id, scope)
		}
	})

	t.Run("structured always persists first call ID across turns", func(t *testing.T) {
		t.Parallel()
		approvals := hosttools.NewApprovals(ToolsServer)
		approvals.Ask("ctx-1", "task-1", "deploy_service", "call-first")
		ht := &hostTools{approvals: approvals}
		exec := ht.middleware(nil)(fakeApprovalExecutor{
			onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
				return func(yield func(a2a.Event, error) bool) {
					yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
				}
			},
		})
		respPart, err := structuredinput.NewResponsePart("call-first", map[string]any{"option": "always"})
		if err != nil {
			t.Fatalf("structuredinput.NewResponsePart() error = %v", err)
		}
		execCtx := &a2asrv.ExecutorContext{
			TaskID:     "task-1",
			ContextID:  "ctx-1",
			StoredTask: permissionTask(t, "call-first", 0),
			Message:    a2a.NewMessage(a2a.MessageRoleUser, respPart),
		}
		for _, err := range exec.Execute(t.Context(), execCtx) {
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
		}
		for i := range 2 {
			id, scope, ok := approvals.Consume("ctx-1", "deploy_service")
			if !ok || id != "call-first" || scope != hosttools.ApprovalAlways {
				t.Fatalf("Approvals.Consume() #%d = (%q, %q, %v), want (%q, %q, true)", i+1, id, scope, ok, "call-first", hosttools.ApprovalAlways)
			}
		}
	})

	t.Run("reject grants nothing", func(t *testing.T) {
		t.Parallel()
		approvals := hosttools.NewApprovals(ToolsServer)
		approvals.Ask("ctx-1", "task-1", "deploy_service", "call-reject")
		ht := &hostTools{approvals: approvals}
		var consumedOK bool
		exec := ht.middleware(nil)(fakeApprovalExecutor{
			onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
				return func(yield func(a2a.Event, error) bool) {
					_, _, consumedOK = approvals.Consume("ctx-1", "deploy_service")
					yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
				}
			},
		})
		execCtx := &a2asrv.ExecutorContext{
			TaskID:     "task-1",
			ContextID:  "ctx-1",
			StoredTask: permissionTask(t, "call-reject", 0),
			Message:    a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("reject")),
		}
		for _, err := range exec.Execute(t.Context(), execCtx) {
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
		}
		if consumedOK {
			t.Fatalf("Approvals.Consume() after reject = true, want false")
		}
	})

	t.Run("unrelated task failure and cancel keep paused task approval", func(t *testing.T) {
		t.Parallel()
		approvals := hosttools.NewApprovals(ToolsServer)
		approvals.Ask("ctx-1", "task-1", "deploy_service", "call-paused")
		ht := &hostTools{approvals: approvals}
		var consumedID, consumedScope string
		var consumedOK bool
		exec := ht.middleware(nil)(fakeApprovalExecutor{
			onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
				return func(yield func(a2a.Event, error) bool) {
					if execCtx.TaskID == "task-2" {
						yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, nil), nil)
						return
					}
					consumedID, consumedScope, consumedOK = approvals.Consume("ctx-1", "deploy_service")
					yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
				}
			},
		})
		otherTask := &a2asrv.ExecutorContext{
			TaskID:    "task-2",
			ContextID: "ctx-1",
			Message:   a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello")),
		}
		for _, err := range exec.Execute(t.Context(), otherTask) {
			if err != nil {
				t.Fatalf("Execute(task-2) error = %v", err)
			}
		}
		for _, err := range exec.Cancel(t.Context(), otherTask) {
			if err != nil {
				t.Fatalf("Cancel(task-2) error = %v", err)
			}
		}
		resumeTask1 := &a2asrv.ExecutorContext{
			TaskID:     "task-1",
			ContextID:  "ctx-1",
			StoredTask: permissionTask(t, "call-paused", 0),
			Message:    a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("once")),
		}
		for _, err := range exec.Execute(t.Context(), resumeTask1) {
			if err != nil {
				t.Fatalf("Execute(task-1) error = %v", err)
			}
		}
		if !consumedOK || consumedID != "call-paused" || consumedScope != hosttools.ApprovalOnce {
			t.Fatalf("Approvals.Consume() = (%q, %q, %v), want (%q, %q, true)", consumedID, consumedScope, consumedOK, "call-paused", hosttools.ApprovalOnce)
		}
	})
}

func TestToolsMiddlewareIgnoresRepliesToOtherQuestions(t *testing.T) {
	t.Parallel()
	approvals := hosttools.NewApprovals(ToolsServer)
	approvals.Ask("ctx-1", "task-1", "deploy_service", "call-2")
	ht := &hostTools{approvals: approvals}
	exec := ht.middleware(nil)(fakeApprovalExecutor{
		onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
			return func(yield func(a2a.Event, error) bool) {
				yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, nil), nil)
			}
		},
	})
	execCtx := &a2asrv.ExecutorContext{
		TaskID:     "task-1",
		ContextID:  "ctx-1",
		StoredTask: permissionTask(t, "call-2", 2),
		Message:    a2a.NewMessage(a2a.MessageRoleUser, a2a.NewDataPart(map[string]any{"option": "once", "seq": 1})),
	}
	for _, err := range exec.Execute(t.Context(), execCtx) {
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
	}
	if id, scope, ok := approvals.Consume("ctx-1", "deploy_service"); ok {
		t.Fatalf("Approvals.Consume() = (%q, %q, true), want false", id, scope)
	}
}

func TestEndedTaskForgetsItsSingleUseApprovals(t *testing.T) {
	t.Parallel()
	approvals := hosttools.NewApprovals(ToolsServer)
	approvals.AllowOnce("ctx-1", "task-1", "deploy_service", "call-1")
	store := (&hostTools{approvals: approvals}).taskStore(newMemory(defaultMemoryLimits, time.Now, nil))
	ctx := t.Context()
	task := &a2a.Task{ID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateInputRequired}}
	v, err := store.Create(ctx, task)
	if err != nil {
		t.Fatalf("Store.Create() error = %v", err)
	}
	failed := &a2a.Task{ID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateFailed}}
	if _, err := store.Update(ctx, &taskstore.UpdateRequest{Task: failed, PrevTask: task, PrevVersion: v}); err != nil {
		t.Fatalf("Store.Update() error = %v", err)
	}
	if id, scope, ok := approvals.Consume("ctx-1", "deploy_service"); ok {
		t.Fatalf("Approvals.Consume() after the task failed = (%q, %q, true), want false", id, scope)
	}
}
