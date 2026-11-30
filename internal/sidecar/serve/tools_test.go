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

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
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

func TestToolsMiddlewareResolvesUserApprovals(t *testing.T) {
	t.Parallel()

	permissionTask := func(callID string) *a2a.Task {
		t.Helper()
		optSchema := &jsonschema.Schema{
			Type: "string",
			OneOf: []*jsonschema.Schema{
				{Const: jsonschema.Ptr[any]("once"), Title: "Allow once"},
				{Const: jsonschema.Ptr[any]("always"), Title: "Always allow"},
				{Const: jsonschema.Ptr[any]("reject"), Title: "Reject"},
			},
		}
		schemaPart, err := structuredinput.NewSchemaPart(callID, &jsonschema.Schema{
			Type:       "object",
			Title:      "host_deploy_service",
			Properties: map[string]*jsonschema.Schema{"option": optSchema},
			Required:   []string{"option"},
		})
		if err != nil {
			t.Fatalf("structuredinput.NewSchemaPart() error = %v", err)
		}
		return &a2a.Task{
			ID:        "task-1",
			ContextID: "ctx-1",
			Status: a2a.TaskStatus{
				State:   a2a.TaskStateInputRequired,
				Message: a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("Permission required"), schemaPart),
			},
		}
	}

	t.Run("plain text once", func(t *testing.T) {
		t.Parallel()
		approvals := hosttools.NewApprovals(ToolsServer)
		stagingArgs := map[string]any{"service": "staging"}
		approvals.Ask("ctx-1", "deploy_service", "call-once", stagingArgs)
		ht := &hostTools{approvals: approvals}
		var consumedID, consumedScope string
		var mismatchOK, consumedOK bool
		exec := ht.middleware(nil)(fakeApprovalExecutor{
			onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
				return func(yield func(a2a.Event, error) bool) {
					_, _, mismatchOK = approvals.Consume("ctx-1", "deploy_service", map[string]any{"service": "production"})
					consumedID, consumedScope, consumedOK = approvals.Consume("ctx-1", "deploy_service", stagingArgs)
					yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
				}
			},
		})
		execCtx := &a2asrv.ExecutorContext{
			TaskID:     "task-1",
			ContextID:  "ctx-1",
			StoredTask: permissionTask("call-once"),
			Message:    a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("once")),
		}
		for _, err := range exec.Execute(t.Context(), execCtx) {
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
		}
		if mismatchOK {
			t.Fatalf("Approvals.Consume(production) = true, want false")
		}
		if !consumedOK || consumedID != "call-once" || consumedScope != hosttools.ApprovalOnce {
			t.Fatalf("Approvals.Consume() = (%q, %q, %v), want (%q, %q, true)", consumedID, consumedScope, consumedOK, "call-once", hosttools.ApprovalOnce)
		}
		if id, scope, ok := approvals.Consume("ctx-1", "deploy_service", stagingArgs); ok {
			t.Fatalf("Approvals.Consume() after turn = (%q, %q, true), want false", id, scope)
		}
	})

	t.Run("structured always persists first call ID across turns", func(t *testing.T) {
		t.Parallel()
		approvals := hosttools.NewApprovals(ToolsServer)
		approvals.Ask("ctx-1", "deploy_service", "call-first", map[string]any{"service": "staging"})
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
			StoredTask: permissionTask("call-first"),
			Message:    a2a.NewMessage(a2a.MessageRoleUser, respPart),
		}
		for _, err := range exec.Execute(t.Context(), execCtx) {
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
		}
		for i, args := range []map[string]any{{"service": "staging"}, {"service": "production"}} {
			id, scope, ok := approvals.Consume("ctx-1", "deploy_service", args)
			if !ok || id != "call-first" || scope != hosttools.ApprovalAlways {
				t.Fatalf("Approvals.Consume() #%d = (%q, %q, %v), want (%q, %q, true)", i+1, id, scope, ok, "call-first", hosttools.ApprovalAlways)
			}
		}
	})

	t.Run("reject grants nothing", func(t *testing.T) {
		t.Parallel()
		approvals := hosttools.NewApprovals(ToolsServer)
		args := map[string]any{"service": "staging"}
		approvals.Ask("ctx-1", "deploy_service", "call-reject", args)
		ht := &hostTools{approvals: approvals}
		var consumedOK bool
		exec := ht.middleware(nil)(fakeApprovalExecutor{
			onExecute: func(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
				return func(yield func(a2a.Event, error) bool) {
					_, _, consumedOK = approvals.Consume("ctx-1", "deploy_service", args)
					yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
				}
			},
		})
		execCtx := &a2asrv.ExecutorContext{
			TaskID:     "task-1",
			ContextID:  "ctx-1",
			StoredTask: permissionTask("call-reject"),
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
}
