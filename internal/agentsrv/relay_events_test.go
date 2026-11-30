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
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/a2atext"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/agentproxy"
)

func TestMergeRelayedForwardsWorkingProgress(t *testing.T) {
	t.Parallel()
	relayed := newRelayEvents()
	exec := &observedExecutor{relayed: relayed}
	execCtx := &a2asrv.ExecutorContext{TaskID: "parent-1", ContextID: "ctx-1"}
	claims := agentproxy.Claims{TaskID: "parent-1", ContextID: "ctx-1"}

	started := make(chan struct{})
	proceed := make(chan struct{})
	inner := func(yield func(a2a.Event, error) bool) {
		if !yield(a2a.NewSubmittedTask(execCtx, a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("ask"))), nil) {
			return
		}
		close(started)
		<-proceed
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
	}

	var got []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev, err := range exec.mergeRelayed(execCtx, iter.Seq2[a2a.Event, error](inner)) {
			if err != nil {
				t.Errorf("mergeRelayed() error = %v, want nil", err)
				return
			}
			if u, ok := ev.(*a2a.TaskStatusUpdateEvent); ok && u.Status.State == a2a.TaskStateWorking && u.Status.Message != nil {
				got = append(got, a2atext.Message(u.Status.Message))
			}
		}
	}()

	<-started
	child := a2a.TaskInfo{TaskID: "child-1", ContextID: "child-ctx"}
	working := func(text string) *a2a.TaskStatusUpdateEvent {
		return a2a.NewStatusUpdateEvent(child, a2a.TaskStateWorking, a2a.NewMessageForTask(a2a.MessageRoleAgent, child, a2a.NewTextPart(text)))
	}
	relayed.publish(claims, "o11y", working("Running grafana_query_prometheus"))
	relayed.publish(claims, "o11y", a2a.NewStatusUpdateEvent(child, a2a.TaskStateCompleted,
		a2a.NewMessageForTask(a2a.MessageRoleAgent, child, a2a.NewTextPart("done"))))
	relayed.publish(claims, "o11y", a2a.NewStatusUpdateEvent(child, a2a.TaskStateWorking, nil))
	relayed.publish(agentproxy.Claims{TaskID: "other", ContextID: "ctx-2"}, "o11y", working("wrong parent"))
	relayed.publish(claims, "o11y", working("Finished grafana_query_prometheus"))
	close(proceed)
	<-done

	want := []string{"[o11y] Running grafana_query_prometheus", "[o11y] Finished grafana_query_prometheus"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("mergeRelayed() wrong result (-want +got) diff = %s", diff)
	}
}
