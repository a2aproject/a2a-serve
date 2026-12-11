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
	"iter"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
)

// stuckTransport sends one event on a stream, and then blocks until unblock
// is closed, whatever its context.
type stuckTransport struct {
	a2aclient.Transport
	unblock chan struct{}
}

func (s *stuckTransport) SendStreamingMessage(context.Context, a2aclient.ServiceParams, *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if !yield(a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("working")), nil) {
			return
		}
		<-s.unblock
	}
}

func TestForwarderStreamEndsWhenContextIsDone(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		stop func(cancelCall, closeNode context.CancelFunc)
	}{
		{name: "caller gone", stop: func(cancelCall, _ context.CancelFunc) { cancelCall() }},
		{name: "node closed", stop: func(_, closeNode context.CancelFunc) { closeNode() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			node, closeNode := context.WithCancel(t.Context())
			defer closeNode()
			ctx, cancelCall := context.WithCancel(t.Context())
			defer cancelCall()
			tr := &stuckTransport{unblock: make(chan struct{})}
			released := make(chan struct{})
			f := &forwarder{
				base:   node,
				open:   func(context.Context) (a2aclient.Transport, func(), error) { return tr, func() { close(released) }, nil },
				params: func(context.Context) a2aclient.ServiceParams { return nil },
			}

			ended := make(chan error, 1)
			go func() {
				var last error
				for ev, err := range f.SendStreamingMessage(ctx, &a2a.SendMessageRequest{}) {
					if ev != nil {
						tt.stop(cancelCall, closeNode)
					}
					last = err
				}
				ended <- last
			}()

			select {
			case err := <-ended:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("forwarder.SendStreamingMessage() error = %v, want %v", err, context.Canceled)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("forwarder.SendStreamingMessage() didn't end once its context was done")
			}
			select {
			case <-released:
				t.Fatalf("forwarder.SendStreamingMessage() released the transport while the stream still ran")
			default:
			}
			close(tr.unblock)
			select {
			case <-released:
			case <-time.After(10 * time.Second):
				t.Fatalf("forwarder.SendStreamingMessage() didn't release the transport after the stream ended")
			}
		})
	}
}
