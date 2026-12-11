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
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/core/approval"
	"github.com/a2aproject/a2a-serve/core/contact"
)

func TestApprovalQueueForgetsTheOldestApprovals(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("x", 1000)
	tests := []struct {
		name   string
		limits approvalLimits
		want   []bool
	}{
		{name: "within the limits", limits: approvalLimits{Count: 10, Bytes: 1 << 20}, want: []bool{true, true, true}},
		{name: "past the count", limits: approvalLimits{Count: 2, Bytes: 1 << 20}, want: []bool{false, true, true}},
		{name: "past the bytes", limits: approvalLimits{Count: 10, Bytes: 5000}, want: []bool{false, true, true}},
		{name: "one approval past the bytes", limits: approvalLimits{Count: 10, Bytes: 1000}, want: []bool{false, false, false}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Unix(0, 0)
			q := newApprovalQueue(func() time.Time { return now }, tc.limits)
			ids := []a2a.TaskID{"t1", "t2", "t3"}
			for _, id := range ids {
				msg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(text))
				task := &a2a.Task{ID: "contact-" + id, Status: a2a.TaskStatus{State: a2a.TaskStateInputRequired, Message: msg}}
				q.add(&pendingApproval{turn: contact.Turn{TaskID: string(id)}, contact: "c", task: task, approval: &approval.Request{Text: text}})
				now = now.Add(time.Second)
			}

			var got []bool
			for _, id := range ids {
				got = append(got, q.next(id) != nil)
			}

			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("approvalQueue.next() kept wrong approvals (-want +got) diff = %s", diff)
			}
		})
	}
}
