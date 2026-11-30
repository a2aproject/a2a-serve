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
	"iter"
	"strings"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/a2aproject/a2a-serve/internal/a2atext"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/agentproxy"
	"github.com/a2aproject/a2a-serve/internal/question"
)

// relayEvents forwards live progress events streamed from contacts into the
// parent turn's event stream, so streaming callers see downstream work as it
// happens.
type relayEvents struct {
	mu   sync.Mutex
	subs map[a2a.TaskID]chan a2a.Event
}

const relayEventBuffer = 64

func newRelayEvents() *relayEvents {
	return &relayEvents{subs: map[a2a.TaskID]chan a2a.Event{}}
}

func (r *relayEvents) subscribe(taskID a2a.TaskID) (<-chan a2a.Event, func()) {
	ch := make(chan a2a.Event, relayEventBuffer)
	r.mu.Lock()
	r.subs[taskID] = ch
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		if r.subs[taskID] == ch {
			delete(r.subs, taskID)
		}
		r.mu.Unlock()
	}
}

func (r *relayEvents) publish(claims agentproxy.Claims, contact string, ev a2a.Event) {
	if claims.TaskID == "" {
		return
	}
	u, ok := ev.(*a2a.TaskStatusUpdateEvent)
	if !ok || u.Status.State != a2a.TaskStateWorking || u.Status.Message == nil {
		return
	}
	if question.FromStatus(u.Status) != nil {
		return
	}
	text := strings.TrimSpace(a2atext.Message(u.Status.Message))
	if text == "" {
		return
	}
	taskID := a2a.TaskID(claims.TaskID)
	info := a2a.TaskInfo{TaskID: taskID, ContextID: claims.ContextID}
	msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, info, a2a.NewTextPart("["+contact+"] "+text))
	fwd := a2a.NewStatusUpdateEvent(info, a2a.TaskStateWorking, msg)

	r.mu.Lock()
	ch := r.subs[taskID]
	if ch != nil {
		select {
		case ch <- fwd:
		default:
		}
	}
	r.mu.Unlock()
}

func stopsTurn(ev a2a.Event) bool {
	state, ok := eventState(ev)
	if !ok {
		return false
	}
	return state.Terminal() || state == a2a.TaskStateInputRequired || state == a2a.TaskStateAuthRequired
}

func (e *observedExecutor) mergeRelayed(execCtx *a2asrv.ExecutorContext, events iter.Seq2[a2a.Event, error]) iter.Seq2[a2a.Event, error] {
	if e.relayed == nil {
		return events
	}
	return func(yield func(a2a.Event, error) bool) {
		type item struct {
			ev  a2a.Event
			err error
		}
		inner := make(chan item)
		done := make(chan struct{})
		go func() {
			defer close(inner)
			for ev, err := range events {
				select {
				case inner <- item{ev: ev, err: err}:
				case <-done:
					return
				}
			}
		}()
		defer close(done)

		relayed, unsub := e.relayed.subscribe(execCtx.TaskID)
		defer unsub()

		// pass yields an event of the turn. Relayed events that arrived
		// before the turn stopped go out ahead of the event that stops it.
		pass := func(it item) bool {
			if it.err != nil || stopsTurn(it.ev) {
				for drained := false; !drained; {
					select {
					case ev := <-relayed:
						if !yield(ev, nil) {
							return false
						}
					default:
						drained = true
					}
				}
				relayed = nil
			}
			return yield(it.ev, it.err)
		}

		// The first event of the turn creates the task, so nothing is
		// relayed before it.
		it, ok := <-inner
		if !ok || !yield(it.ev, it.err) {
			return
		}
		if it.err != nil || stopsTurn(it.ev) {
			relayed = nil
		}
		for {
			select {
			case it, ok := <-inner:
				if !ok || !pass(it) {
					return
				}
			case ev := <-relayed:
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
}
