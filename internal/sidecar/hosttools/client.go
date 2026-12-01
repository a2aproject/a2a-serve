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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/a2aproject/a2a-serve/core/egress"
)

const (
	// ProtocolVersion is the MCP version the client asks for.
	ProtocolVersion = "2026-07-28"
	// HooksCapability is the experimental capability of a host that
	// answers hooks.
	HooksCapability = "a2a-sidecar/hooks"
	// HeaderOrigin says who sent a request to the endpoint.
	HeaderOrigin = "A2A-Sidecar-Origin"
	// HeaderToken carries the run-scoped authentication token on requests
	// to a loopback HTTP tools endpoint.
	HeaderToken = "A2A-Sidecar-Token"
	// HeaderContext carries the A2A context of the agent process that sent
	// a request from the sandbox.
	HeaderContext = egress.ProxyHeaderContext
	// HeaderTask carries the task that the agent process works on.
	HeaderTask = egress.ProxyHeaderTask
	// HeaderCall carries the approved tool call ID on a tools/call request
	// forwarded from the sandbox when hooks/beforeTool is enabled.
	HeaderCall = "A2A-Sidecar-Call"
	// HeaderApproval carries the approval scope (ApprovalOnce or
	// ApprovalAlways) on a tools/call request forwarded from the sandbox
	// when hooks/beforeTool is enabled.
	HeaderApproval = "A2A-Sidecar-Approval"
	// ApprovalOnce marks a single-use tools/call approval (from
	// hooks/beforeTool "allow" or caller "once").
	ApprovalOnce = "once"
	// ApprovalAlways marks a session-wide tools/call approval (from caller
	// "always").
	ApprovalAlways = "always"
	// OriginSidecar is the origin of a2a-serve-sidecar's own session.
	OriginSidecar = "a2a-serve-sidecar"
	// OriginSandbox is the origin of the agent's requests, which a2a-serve-sidecar
	// forwards from the sandbox.
	OriginSandbox = "sandbox"
	// MaxMessage bounds an answer of the endpoint.
	MaxMessage = 1 << 20
	// maxConns bounds the requests to the endpoint at once.
	maxConns = 16
)

// Client is an MCP client of the endpoint.
type Client struct {
	ep  Endpoint
	hc  *http.Client
	mcp *mcp.Client

	// renewing serializes reconnecting when a legacy stateful server forgets its session.
	renewing sync.Mutex

	mu         sync.Mutex
	session    *mcp.ClientSession
	registered map[string]bool
	closed     bool
}

// HookSupport is what the host advertises of the hooks.
type HookSupport struct {
	BeforeTool bool `json:"beforeTool"`
	AfterTool  bool `json:"afterTool"`
}

// RPCError is a JSON-RPC error returned by the endpoint.
type RPCError = jsonrpc.Error

// Dial connects to the endpoint ep using MCP streamable HTTP: it probes
// stateless MCP 2026-07-28 with server/discover and falls back to legacy
// initialize and notifications/initialized for older endpoints. Its requests
// say they come from a2a-serve-sidecar in HeaderOrigin.
func Dial(ctx context.Context, ep Endpoint, version string) (*Client, error) {
	return DialThrough(ctx, ep, version, ep.Transport())
}

// DialThrough is Dial with requests sent through rt, such as
// [Endpoint.Proxy] to act as the agent does.
func DialThrough(ctx context.Context, ep Endpoint, version string, rt http.RoundTripper) (*Client, error) {
	c := &Client{
		ep: ep,
		hc: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				r := req.Clone(req.Context())
				r.Header.Set(HeaderOrigin, OriginSidecar)
				if ep.token != "" {
					r.Header.Set(HeaderToken, ep.token)
				}
				resp, err := rt.RoundTrip(r)
				if err != nil {
					return nil, err
				}
				resp.Body = &boundedBody{ReadCloser: resp.Body, remaining: MaxMessage}
				return resp, nil
			}),
			CheckRedirect: noRedirects,
		},
		mcp: mcp.NewClient(
			&mcp.Implementation{Name: "a2a-serve-sidecar", Version: version},
			&mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}},
		),
		registered: make(map[string]bool),
	}
	for _, method := range []string{MethodBeforeTool, MethodAfterTool} {
		if err := c.registerMethod(method); err != nil {
			c.hc.CloseIdleConnections()
			return nil, err
		}
	}
	cs, err := c.connect(ctx)
	if err != nil {
		c.hc.CloseIdleConnections()
		return nil, err
	}
	c.session = cs
	return c, nil
}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Hooks returns the hooks the host advertised in its discover or initialize result.
func (c *Client) Hooks() HookSupport {
	cs := c.current()
	if cs == nil || cs.InitializeResult() == nil || cs.InitializeResult().Capabilities == nil {
		return HookSupport{}
	}
	val, ok := cs.InitializeResult().Capabilities.Experimental[HooksCapability]
	if !ok {
		return HookSupport{}
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return HookSupport{}
	}
	var h HookSupport
	if err := json.Unmarshal(raw, &h); err != nil {
		return HookSupport{}
	}
	return h
}

func (c *Client) connect(ctx context.Context) (*mcp.ClientSession, error) {
	cs, err := c.mcp.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             c.ep.URL(),
		HTTPClient:           c.hc,
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
		MaxEventSize:         MaxMessage,
	}, nil)
	if err != nil {
		return nil, c.wrapError("connect", err)
	}
	return cs, nil
}

func (c *Client) current() *mcp.ClientSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

func (c *Client) renew(ctx context.Context, stale *mcp.ClientSession) error {
	c.renewing.Lock()
	defer c.renewing.Unlock()
	c.mu.Lock()
	if c.closed || c.session != stale {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	cs, err := c.connect(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		if cerr := cs.Close(); cerr != nil {
			slog.Debug("closing renewed session on closed client", "error", cerr)
		}
		return nil
	}
	c.session = cs
	c.mu.Unlock()
	if stale != nil {
		if err := stale.Close(); err != nil {
			slog.Debug("closing a session that the tools endpoint forgot", "error", err)
		}
	}
	return nil
}

func (c *Client) withSession(ctx context.Context, op string, fn func(*mcp.ClientSession) error) error {
	cs := c.current()
	if cs == nil {
		return c.ep.errorf("%s: the client is closed", op)
	}
	err := fn(cs)
	if err == nil {
		return nil
	}
	if !errors.Is(err, mcp.ErrSessionMissing) && (ctx.Err() != nil || c.current() == cs) {
		return c.wrapError(op, err)
	}
	if rerr := c.renew(ctx, cs); rerr != nil {
		return rerr
	}
	next := c.current()
	if next == nil {
		return c.ep.errorf("%s: the client is closed", op)
	}
	if err := fn(next); err != nil {
		return c.wrapError(op, err)
	}
	return nil
}

// ListTools lists the tools advertised by the endpoint.
func (c *Client) ListTools(ctx context.Context) ([]*mcp.Tool, error) {
	var tools []*mcp.Tool
	err := c.withSession(ctx, "tools/list", func(cs *mcp.ClientSession) error {
		res, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			return err
		}
		tools = res.Tools
		return nil
	})
	return tools, err
}

func (c *Client) registerMethod(method string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.registered[method] {
		return nil
	}
	if err := mcp.AddSendingCustomMethod[*rawParams, *rawResult](c.mcp, method); err != nil {
		return err
	}
	c.registered[method] = true
	return nil
}

// Call sends the custom request method with params and decodes its result into
// result. When a legacy stateful endpoint forgot the session, it starts a new
// one and sends the request again.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	if err := c.registerMethod(method); err != nil {
		return c.wrapError(method, err)
	}
	rp, err := toRawParams(params)
	if err != nil {
		return c.wrapError(method, err)
	}
	return c.withSession(ctx, method, func(cs *mcp.ClientSession) error {
		res, err := mcp.CallCustomMethod[*rawParams, *rawResult](ctx, cs, method, rp)
		if err != nil || result == nil {
			return err
		}
		if err := json.Unmarshal(res.data, result); err != nil {
			return fmt.Errorf("decoding the result: %w", err)
		}
		return nil
	})
}

// Close ends the session.
func (c *Client) Close(_ context.Context) error {
	defer c.hc.CloseIdleConnections()
	c.mu.Lock()
	c.closed = true
	cs := c.session
	c.session = nil
	c.mu.Unlock()
	if cs == nil {
		return nil
	}
	if err := cs.Close(); err != nil {
		return c.wrapError("ending the session", err)
	}
	return nil
}

func (c *Client) wrapError(op string, err error) error {
	// go-sdk wraps transport failures with internal jsonrpc2.ErrRejected (-32005);
	// only surface genuine JSON-RPC errors returned by the endpoint as *RPCError.
	if jerr, ok := errors.AsType[*RPCError](err); ok && jerr.Code != -32005 {
		return &RPCError{Code: jerr.Code, Message: c.redact(jerr.Message)}
	}
	if uerr, ok := errors.AsType[*url.Error](err); ok {
		err = uerr.Err
	}
	if msg := err.Error(); c.ep.url != nil && c.ep.url.RawQuery != "" && strings.Contains(msg, c.ep.URL()) {
		return c.ep.errorf("%s: %s", op, c.redact(msg))
	}
	return c.ep.errorf("%s: %w", op, err)
}

func (c *Client) redact(s string) string {
	if c.ep.url == nil || c.ep.url.RawQuery == "" {
		return s
	}
	return strings.ReplaceAll(s, c.ep.URL(), c.ep.String())
}

type rawParams struct {
	mcp.ParamsBase
	fields map[string]any
}

func (p *rawParams) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(p.fields)+1)
	maps.Copy(out, p.fields)
	if len(p.Meta) > 0 {
		out["_meta"] = p.Meta
	}
	return json.Marshal(out)
}

func toRawParams(params any) (*rawParams, error) {
	if params == nil {
		return &rawParams{}, nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	return &rawParams{fields: fields}, nil
}

type rawResult struct {
	mcp.ResultBase
	data json.RawMessage
}

func (r *rawResult) UnmarshalJSON(b []byte) error {
	r.data = bytes.Clone(b)
	return nil
}

type boundedBody struct {
	io.ReadCloser
	remaining int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if int64(len(p)) > b.remaining+1 {
		p = p[:b.remaining+1]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	if b.remaining < 0 {
		return 0, fmt.Errorf("the answer is over %d bytes", MaxMessage)
	}
	return n, err
}
