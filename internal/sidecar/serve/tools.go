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
	"net/http"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/a2aproject/a2a-go/v2/integrations/executor/a2aacp"

	"github.com/a2aproject/a2a-serve/core/a2aserve"
	"github.com/a2aproject/a2a-serve/core/egress"
	"github.com/a2aproject/a2a-serve/internal/question"
	"github.com/a2aproject/a2a-serve/internal/sidecar/hosttools"
)

const (
	// ToolsHost is the name at which the Docker sandbox reaches the
	// host's tools endpoint, on port 80. The boundary sends its requests
	// to the endpoint, so no port of this machine is open to the sandbox.
	ToolsHost = "tools.sidecar.internal"
	// ToolsServer names the MCP server of the tools endpoint in the
	// agent's sessions.
	ToolsServer = "host"
	// toolsDialTimeout bounds the start of the session with the tools
	// endpoint, and toolsCloseTimeout its end when a2a-serve-sidecar fails.
	toolsDialTimeout  = 10 * time.Second
	toolsCloseTimeout = 5 * time.Second
)

// parseTools parses --tools, or returns nil without it.
func parseTools(v, sandbox string) (*hosttools.Endpoint, error) {
	if v == "" {
		return nil, nil
	}
	ep, err := hosttools.Parse(v)
	if err != nil {
		return nil, usagef("invalid --tools: %w", err)
	}
	if ep.Unix() && sandbox == SandboxLocal {
		return nil, usagef("--tools unix:// needs --sandbox docker, gvisor or bwrap: with --sandbox local the agent connects to the tools endpoint itself, so pass an http:// URL")
	}
	return &ep, nil
}

// hostTools is the session of a2a-serve-sidecar with the host's tools endpoint.
type hostTools struct {
	ep        hosttools.Endpoint
	client    *hosttools.Client
	hooks     *hosttools.Hooks
	approvals *hosttools.Approvals
	// proxy forwards the agent's requests from the sandbox.
	proxy *hosttools.Proxy
}

// startTools starts a session with the tools endpoint ep, and reads which
// hooks it answers.
func startTools(ctx context.Context, ep hosttools.Endpoint, version string, log *slog.Logger) (*hostTools, error) {
	ctx, cancel := context.WithTimeout(ctx, toolsDialTimeout)
	defer cancel()
	c, err := hosttools.Dial(ctx, ep, version)
	if err != nil {
		return nil, fmt.Errorf("connecting to --tools: %w", err)
	}
	var approvals *hosttools.Approvals
	if c.Hooks().BeforeTool {
		approvals = hosttools.NewApprovals(ToolsServer)
	}
	hooks := hosttools.NewHooks(c, hosttools.DefaultHookTimeouts, log, approvals)
	s := hooks.Support()
	log.Info("connected to the tools endpoint", "endpoint", ep.String(), "beforeTool", s.BeforeTool, "afterTool", s.AfterTool)
	return &hostTools{ep: ep, client: c, hooks: hooks, approvals: approvals, proxy: ep.ProxyWithApprovals(approvals)}, nil
}

// server returns the MCP server of the tools endpoint as the agent
// reaches it: at ToolsHost in a Docker sandbox, without the query of the
// URL, which the boundary adds, and at the endpoint's own URL on this
// machine, with the endpoint's token, which the boundary adds otherwise.
func (t *hostTools) server(sandbox string) a2aserve.MCPServer {
	if sandbox == SandboxLocal {
		srv := a2aserve.MCPServer{Name: ToolsServer, URL: t.ep.URL()}
		if tok := t.ep.Token(); tok != "" {
			srv.Headers = map[string]string{hosttools.HeaderToken: tok}
		}
		return srv
	}
	return a2aserve.MCPServer{Name: ToolsServer, URL: "http://" + ToolsHost + t.ep.Path()}
}

// wrapRouter returns the wrapper that routes ToolsHost of a router to the
// tools endpoint, or nil without t. task returns the task of the process of
// a context.
func (t *hostTools) wrapRouter(task func(contextID string) string) func(egress.Router) egress.Router {
	if t == nil {
		return nil
	}
	return func(next egress.Router) egress.Router { return t.router(next, task) }
}

// router returns next, which also routes ToolsHost to the tools endpoint.
// It intercepts the hosts that next does.
func (t *hostTools) router(next egress.Router, task func(contextID string) string) egress.Router {
	r := toolsRouter{next: next, proxy: t.proxy, task: task}
	if ih, ok := next.(egress.InterceptHosts); ok {
		return interceptingToolsRouter{toolsRouter: r, hosts: ih}
	}
	return r
}

// deciders returns the tool deciders of the hooks, or none without t.
func (t *hostTools) deciders() []a2aserve.ToolDecider {
	if t == nil || !t.hooks.Support().BeforeTool {
		return nil
	}
	return []a2aserve.ToolDecider{t.hooks}
}

// toolDone returns the ToolDone hook of the hooks, or nil without t.
func (t *hostTools) toolDone() func(context.Context, a2aserve.ToolResult) {
	if t == nil || !t.hooks.Support().AfterTool {
		return nil
	}
	return t.hooks.ToolDone
}

// forget returns a callback that drops session-scoped host tool approvals when
// a conversation is evicted, or nil when approvals aren't tracked.
func (t *hostTools) forget() func(string) {
	if t == nil || t.approvals == nil {
		return nil
	}
	return t.approvals.Forget
}

// middleware returns inner wrapped so user approval replies to input-required
// tasks resolve pending host tool asks, and completed turns clear unused
// single-use grants.
func (t *hostTools) middleware(inner func(a2asrv.AgentExecutor) a2asrv.AgentExecutor) func(a2asrv.AgentExecutor) a2asrv.AgentExecutor {
	if t == nil || t.approvals == nil {
		return inner
	}
	return func(next a2asrv.AgentExecutor) a2asrv.AgentExecutor {
		if inner != nil {
			next = inner(next)
		}
		return &toolApprovalMiddleware{next: next, approvals: t.approvals}
	}
}

type toolApprovalMiddleware struct {
	next      a2asrv.AgentExecutor
	approvals *hosttools.Approvals
}

var (
	_ a2asrv.AgentExecutor         = (*toolApprovalMiddleware)(nil)
	_ a2asrv.AgentExecutionCleaner = (*toolApprovalMiddleware)(nil)
)

func (m *toolApprovalMiddleware) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	if execCtx.StoredTask != nil && execCtx.Message != nil {
		if _, _, isContact := askedApproval(execCtx.StoredTask); !isContact {
			if q := question.FromStatus(execCtx.StoredTask.Status); q != nil && q.Check(question.ReplyRef(execCtx.Message)) == question.Matches {
				if opt, ok := replyOption(execCtx.Message, q); ok {
					switch opt.ID {
					case a2aacp.OptionOnce:
						m.approvals.ResolveAsk(execCtx.ContextID, q.ID, true, false)
					case a2aacp.OptionAlways:
						m.approvals.ResolveAsk(execCtx.ContextID, q.ID, true, true)
					case a2aacp.OptionReject, a2aacp.OptionRejectAlways, a2aacp.OptionCancel:
						m.approvals.ResolveAsk(execCtx.ContextID, q.ID, false, false)
					}
				}
			}
		}
	}
	return func(yield func(a2a.Event, error) bool) {
		paused := false
		defer func() {
			if !paused {
				m.approvals.ClearTurn(execCtx.ContextID, string(execCtx.TaskID))
			}
		}()
		for ev, err := range m.next.Execute(ctx, execCtx) {
			if state, ok := stateOf(ev); ok {
				paused = state == a2a.TaskStateInputRequired || state == a2a.TaskStateAuthRequired
			}
			if !yield(ev, err) {
				return
			}
		}
	}
}

func (m *toolApprovalMiddleware) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		defer m.approvals.ClearTurn(execCtx.ContextID, string(execCtx.TaskID))
		for ev, err := range m.next.Cancel(ctx, execCtx) {
			if !yield(ev, err) {
				return
			}
		}
	}
}

// taskStore returns s, which also forgets the unused single-use grants of
// a task once it ends, such as when its agent stopped while it waited for
// an answer, or s alone when approvals aren't tracked.
func (t *hostTools) taskStore(s taskstore.Store) taskstore.Store {
	if t == nil || t.approvals == nil {
		return s
	}
	return endingTasks{Store: s, approvals: t.approvals}
}

type endingTasks struct {
	taskstore.Store
	approvals *hosttools.Approvals
}

func (s endingTasks) Update(ctx context.Context, req *taskstore.UpdateRequest) (taskstore.TaskVersion, error) {
	v, err := s.Store.Update(ctx, req)
	if err == nil && req.Task.Status.State.Terminal() {
		s.approvals.ClearTurn(req.Task.ContextID, string(req.Task.ID))
	}
	return v, err
}

func (m *toolApprovalMiddleware) Cleanup(ctx context.Context, execCtx *a2asrv.ExecutorContext, result a2a.SendMessageResult, err error) {
	if c, ok := m.next.(a2asrv.AgentExecutionCleaner); ok {
		c.Cleanup(ctx, execCtx, result, err)
	}
}

// closeTools sends the afterTool hooks that wait until ctx ends, and ends
// the session with the tools endpoint.
func (s *Server) closeTools(ctx context.Context) error {
	if s.tools == nil {
		return nil
	}
	t := s.tools
	s.tools = nil
	t.hooks.Close(ctx)
	defer t.proxy.CloseIdleConnections()
	return t.client.Close(ctx)
}

// toolsRouter routes plain HTTP to ToolsHost:80 to the tools endpoint
// through proxy, with the context and task of the process, and other
// connections by next.
type toolsRouter struct {
	next  egress.Router
	proxy *hosttools.Proxy
	task  func(contextID string) string
}

func (r toolsRouter) Route(ctx context.Context, f egress.Flow) (egress.Route, error) {
	if f.Host != ToolsHost {
		return r.next.Route(ctx, f)
	}
	if f.Port != 80 {
		return egress.Refuse(http.StatusForbidden, "the tools endpoint is at port 80"), nil
	}
	key := f.Key
	rt := r.proxy.For(key, func() string { return r.task(key) })
	return egress.HTTP(func(http.RoundTripper) http.RoundTripper { return rt }), nil
}

// interceptingToolsRouter is a toolsRouter whose next router names the
// hosts it intercepts. The tools endpoint takes plain HTTP only, so it adds
// none.
type interceptingToolsRouter struct {
	toolsRouter
	hosts egress.InterceptHosts
}

func (r interceptingToolsRouter) Hosts() []string { return r.hosts.Hosts() }
