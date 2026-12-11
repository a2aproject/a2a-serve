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
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/netprovider"
)

type fakeHost struct {
	mu     sync.Mutex
	health []netprovider.Health
}

func (h *fakeHost) Health(health netprovider.Health) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.health = append(h.health, health)
}

func (h *fakeHost) states() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, u := range h.health {
		out = append(out, u.State)
	}
	return out
}

type fakeNode struct {
	mu      sync.Mutex
	up      bool
	handler a2asrv.RequestHandler
	ctx     context.Context
	cancel  context.CancelFunc
	closed  bool
}

func (n *fakeNode) connected() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.up
}

func (n *fakeNode) setUp(up bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.up = up
}

func (n *fakeNode) listen(h func(context.Context) a2asrv.RequestHandler) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ctx, n.cancel = context.WithCancel(context.Background())
	n.handler = h(n.ctx)
}

func (n *fakeNode) transport(nm name) (a2aclient.Transport, error) {
	return &fakeTransport{name: nm, destroyed: &destroyCounter{counts: map[string]int{}}}, nil
}

func (n *fakeNode) close() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closed = true
	if n.cancel != nil {
		n.cancel()
	}
	return nil
}

func (n *fakeNode) state() (handler a2asrv.RequestHandler, closed bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.handler, n.closed
}

// fakeNetwork opens fake nodes while the node is reachable.
type fakeNetwork struct {
	mu        sync.Mutex
	reachable bool
	opened    []*fakeNode
}

func (f *fakeNetwork) open(context.Context, settings, identity, name) (node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.reachable {
		return nil, errors.New("connection refused")
	}
	n := &fakeNode{up: true}
	f.opened = append(f.opened, n)
	return n, nil
}

func (f *fakeNetwork) setReachable(r bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reachable = r
}

func (f *fakeNetwork) nodes() []*fakeNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*fakeNode(nil), f.opened...)
}

func joinedProvider(t *testing.T, h *fakeHost, f *fakeNetwork) *provider {
	t.Helper()
	p := newProvider(h, f.open)
	if _, err := p.Join(t.Context(), netprovider.JoinRequest{Agent: "coder", URL: "http://127.0.0.1:46357?namespace=demo", Token: testSecret, Private: true}); err != nil {
		t.Fatalf("provider.Join() error = %v", err)
	}
	p.mu.Lock()
	p.handler = func(ctx context.Context) a2asrv.RequestHandler { return newInbound(ctx, nil, p.self, p.id) }
	p.node.listen(p.handler)
	p.mu.Unlock()
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("provider.Close() error = %v", err)
		}
	})
	return p
}

func TestCheckJoinsTheNodeAgain(t *testing.T) {
	t.Parallel()
	h := &fakeHost{}
	f := &fakeNetwork{reachable: true}
	p := joinedProvider(t, h, f)
	first := f.nodes()[0]

	p.check(t.Context())
	if got := h.states(); got != nil {
		t.Fatalf("check() with the connection up health states = %v, want none", got)
	}

	first.setUp(false)
	f.setReachable(false)
	p.check(t.Context())
	p.check(t.Context())
	f.setReachable(true)
	p.check(t.Context())
	p.check(t.Context())

	if diff := cmp.Diff([]string{netprovider.HealthDisconnected, netprovider.HealthOK}, h.states()); diff != "" {
		t.Fatalf("check() health states wrong result (-want +got) diff = %s", diff)
	}
	nodes := f.nodes()
	if len(nodes) != 2 {
		t.Fatalf("check() opened %d nodes, want 2", len(nodes))
	}
	firstHandler, closed := first.state()
	if !closed {
		t.Fatalf("check() left the lost node open")
	}
	if firstHandler.(*inbound).base.Err() == nil {
		t.Fatalf("check() left the calls of the lost node running")
	}
	handler, closed := nodes[1].state()
	if handler == nil || closed {
		t.Fatalf("check() new node handler = %v, closed = %v; want listening and open", handler, closed)
	}
	if handler.(*inbound).slots == firstHandler.(*inbound).slots {
		t.Fatalf("check() new node shares the call slots of the lost node")
	}
	tr, err := p.peerTransport(name{org: "a2a", ns: "demo", agent: "reviewer"})
	if err != nil {
		t.Fatalf("provider.peerTransport() error = %v", err)
	}
	destroy(tr)
}

func TestNextCheck(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		wait time.Duration
		ok   bool
		want time.Duration
	}{
		{name: "connected", wait: 40 * time.Second, ok: true, want: checkEvery},
		{name: "first failure", wait: checkEvery, ok: false, want: 2 * checkEvery},
		{name: "repeated failure", wait: 40 * time.Second, ok: false, want: maxCheckEvery},
		{name: "at the cap", wait: maxCheckEvery, ok: false, want: maxCheckEvery},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := nextCheck(tt.wait, tt.ok); got != tt.want {
				t.Fatalf("nextCheck(%v, %v) = %v, want %v", tt.wait, tt.ok, got, tt.want)
			}
		})
	}
}
