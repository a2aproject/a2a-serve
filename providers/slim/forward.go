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

package main

import (
	"context"
	"iter"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	slim_rpc "github.com/agntcy/slim-bindings-go/v3/slim_rpc"

	"github.com/a2aproject/a2a-serve/internal/hops"
)

// forwarder serves A2A requests by sending them on, with the params that
// params returns for the request, with a transport that open returns for
// each request. release is called once the request is done, after the last
// event of a stream. Requests end once base, if set, is done.
type forwarder struct {
	base   context.Context
	open   func(ctx context.Context) (t a2aclient.Transport, release func(), err error)
	params func(ctx context.Context) a2aclient.ServiceParams
}

// bind returns ctx, which also ends once f.base is done.
func (f *forwarder) bind(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	if f.base == nil {
		return ctx, func() { cancel(nil) }
	}
	stop := context.AfterFunc(f.base, func() { cancel(context.Cause(f.base)) })
	return ctx, func() {
		stop()
		cancel(nil)
	}
}

// callHeaders are the headers of a2a-serve agents calling each other that
// the provider carries over SLIM: the caller's token, the hop count that
// ends loops of agents, and the person a call is for.
var callHeaders = []string{"Authorization", hops.Header, "X-A2A-Serve-Caller"}

// outboundParams returns the call headers of the server's request.
func outboundParams(ctx context.Context) a2aclient.ServiceParams {
	cc, ok := a2asrv.CallContextFrom(ctx)
	if !ok {
		return nil
	}
	params := a2aclient.ServiceParams{}
	for _, k := range callHeaders {
		if v, ok := cc.ServiceParams().Get(k); ok {
			params[k] = v
		}
	}
	return params
}

// inboundParams returns the params of a SLIMRPC call for the server: the
// A2A version SLIM callers speak, and the call headers in its metadata.
func inboundParams(ctx context.Context) a2aclient.ServiceParams {
	params := a2aclient.ServiceParams{a2a.SvcParamVersion: {string(a2a.Version)}}
	md, _ := slim_rpc.MetadataFromContext(ctx)
	for mk, v := range md {
		for _, k := range callHeaders {
			if strings.EqualFold(mk, k) {
				params[k] = []string{v}
			}
		}
	}
	return params
}

var _ a2asrv.RequestHandler = (*forwarder)(nil)

func unary[Req, Resp any](ctx context.Context, f *forwarder, req Req, call func(a2aclient.Transport, context.Context, a2aclient.ServiceParams, Req) (Resp, error)) (Resp, error) {
	ctx, cancel := f.bind(ctx)
	defer cancel()
	t, release, err := f.open(ctx)
	if err != nil {
		var zero Resp
		return zero, err
	}
	defer release()
	return call(t, ctx, f.params(ctx), req)
}

func stream[Req any](ctx context.Context, f *forwarder, req Req, call func(a2aclient.Transport, context.Context, a2aclient.ServiceParams, Req) iter.Seq2[a2a.Event, error]) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		ctx, cancel := f.bind(ctx)
		defer cancel()
		t, release, err := f.open(ctx)
		if err != nil {
			yield(nil, err)
			return
		}
		for ev, err := range untilDone(ctx, call(t, ctx, f.params(ctx), req), release) {
			if !yield(ev, err) || err != nil {
				return
			}
		}
	}
}

// untilDone returns the events of seq until ctx is done. seq runs in a
// goroutine of its own, because SLIM streams block on reads that ignore ctx;
// done is called once seq returns.
func untilDone(ctx context.Context, seq iter.Seq2[a2a.Event, error], done func()) iter.Seq2[a2a.Event, error] {
	type item struct {
		ev  a2a.Event
		err error
	}
	return func(yield func(a2a.Event, error) bool) {
		items := make(chan item)
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			defer close(items)
			defer done()
			for ev, err := range seq {
				select {
				case items <- item{ev, err}:
				case <-stop:
					return
				}
			}
		}()
		for {
			select {
			case it, ok := <-items:
				if !ok || !yield(it.ev, it.err) {
					return
				}
			case <-ctx.Done():
				yield(nil, context.Cause(ctx))
				return
			}
		}
	}
}

func (f *forwarder) GetTask(ctx context.Context, req *a2a.GetTaskRequest) (*a2a.Task, error) {
	return unary(ctx, f, req, a2aclient.Transport.GetTask)
}

func (f *forwarder) ListTasks(ctx context.Context, req *a2a.ListTasksRequest) (*a2a.ListTasksResponse, error) {
	return unary(ctx, f, req, a2aclient.Transport.ListTasks)
}

func (f *forwarder) CancelTask(ctx context.Context, req *a2a.CancelTaskRequest) (*a2a.Task, error) {
	return unary(ctx, f, req, a2aclient.Transport.CancelTask)
}

func (f *forwarder) SendMessage(ctx context.Context, req *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	return unary(ctx, f, req, a2aclient.Transport.SendMessage)
}

func (f *forwarder) SubscribeToTask(ctx context.Context, req *a2a.SubscribeToTaskRequest) iter.Seq2[a2a.Event, error] {
	return stream(ctx, f, req, a2aclient.Transport.SubscribeToTask)
}

func (f *forwarder) SendStreamingMessage(ctx context.Context, req *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return stream(ctx, f, req, a2aclient.Transport.SendStreamingMessage)
}

func (f *forwarder) GetTaskPushConfig(ctx context.Context, req *a2a.GetTaskPushConfigRequest) (*a2a.PushConfig, error) {
	return unary(ctx, f, req, a2aclient.Transport.GetTaskPushConfig)
}

func (f *forwarder) ListTaskPushConfigs(ctx context.Context, req *a2a.ListTaskPushConfigRequest) (*a2a.ListTaskPushConfigResponse, error) {
	configs, err := unary(ctx, f, req, a2aclient.Transport.ListTaskPushConfigs)
	if err != nil {
		return nil, err
	}
	return &a2a.ListTaskPushConfigResponse{Configs: configs}, nil
}

func (f *forwarder) CreateTaskPushConfig(ctx context.Context, req *a2a.PushConfig) (*a2a.PushConfig, error) {
	return unary(ctx, f, req, a2aclient.Transport.CreateTaskPushConfig)
}

func (f *forwarder) DeleteTaskPushConfig(ctx context.Context, req *a2a.DeleteTaskPushConfigRequest) error {
	_, err := unary(ctx, f, req, func(t a2aclient.Transport, ctx context.Context, p a2aclient.ServiceParams, req *a2a.DeleteTaskPushConfigRequest) (struct{}, error) {
		return struct{}{}, t.DeleteTaskPushConfig(ctx, p, req)
	})
	return err
}

func (f *forwarder) GetExtendedAgentCard(ctx context.Context, req *a2a.GetExtendedAgentCardRequest) (*a2a.AgentCard, error) {
	return unary(ctx, f, req, a2aclient.Transport.GetExtendedAgentCard)
}
