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
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aext/structuredinput"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/go-cmp/cmp"
	"github.com/google/jsonschema-go/jsonschema"

	"github.com/a2aproject/a2a-serve/internal/a2aerr"
	"github.com/a2aproject/a2a-serve/internal/a2atext"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agentrun"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/agentproxy"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/approvals"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/chat"
	"github.com/a2aproject/a2a-serve/internal/auth"
	"github.com/a2aproject/a2a-serve/internal/messenger/messengertest"
	"github.com/a2aproject/a2a-serve/internal/question"
	"github.com/a2aproject/a2a-serve/internal/store"
	"github.com/a2aproject/a2a-serve/internal/testutil"
	"github.com/a2aproject/a2a-serve/internal/turncount"
)

// turnExecutor cancels like a2aacp: it stops the turn, which ends the
// running Execute, and only then yields the canceled event.
type turnExecutor struct {
	mu       sync.Mutex
	canceled bool
}

func (e *turnExecutor) Execute(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(func(a2a.Event, error) bool) {}
}

func (e *turnExecutor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(nil, err)
			return
		}
		e.mu.Lock()
		e.canceled = true
		e.mu.Unlock()
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func (e *turnExecutor) turnCanceled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.canceled
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server.db")
	seedDB(t, path)
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return st
}

// testApprovals returns an approvals service with a store of its own and
// no way to ask or answer.
func testApprovals(t *testing.T) *approvals.Service {
	t.Helper()
	return approvals.New(approvals.Deps{Records: approvals.NewRecords(approvals.RecordsDeps{Store: openTestStore(t)})})
}

func TestCancelYieldsCanceledBeforeTurnEnds(t *testing.T) {
	t.Parallel()
	inner := &turnExecutor{}
	exec := &observedExecutor{inner: inner, bus: chat.NewBus(), notes: agentrun.NewNotes(), approvals: testApprovals(t)}
	execCtx := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}

	var states []a2a.TaskState
	for ev, err := range exec.Cancel(context.Background(), execCtx) {
		if err != nil {
			t.Fatalf("Cancel() error = %v", err)
		}
		if len(states) == 0 && inner.turnCanceled() {
			t.Fatalf("Cancel() first event after the turn was canceled, want it before, while the execution's queue is open")
		}
		states = append(states, ev.(*a2a.TaskStatusUpdateEvent).Status.State)
	}
	if diff := cmp.Diff([]a2a.TaskState{a2a.TaskStateCanceled}, states); diff != "" {
		t.Fatalf("Cancel() wrong states (-want +got) diff = %s", diff)
	}
	if !inner.turnCanceled() {
		t.Fatalf("Cancel() didn't cancel the turn")
	}
}

func TestCancelStopsTurnAfterConsumerStops(t *testing.T) {
	t.Parallel()
	inner := &turnExecutor{}
	exec := &observedExecutor{inner: inner, bus: chat.NewBus(), notes: agentrun.NewNotes(), approvals: testApprovals(t)}
	execCtx := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// a2asrv stops consuming at the terminal event and cancels the context.
	var states []a2a.TaskState
	for ev, err := range exec.Cancel(ctx, execCtx) {
		if err != nil {
			t.Fatalf("Cancel() error = %v", err)
		}
		states = append(states, ev.(*a2a.TaskStatusUpdateEvent).Status.State)
		cancel()
		break
	}

	if diff := cmp.Diff([]a2a.TaskState{a2a.TaskStateCanceled}, states); diff != "" {
		t.Fatalf("Cancel() wrong states (-want +got) diff = %s", diff)
	}
	if !inner.turnCanceled() {
		t.Fatalf("Cancel() didn't cancel the turn")
	}
}

func TestCancelKeepsTheNotesAndRelayedEventsOfTheExecution(t *testing.T) {
	t.Parallel()
	relayed := newRelayEvents()
	exec := &observedExecutor{inner: &turnExecutor{}, bus: chat.NewBus(), notes: agentrun.NewNotes(), approvals: testApprovals(t), relayed: relayed}
	execCtx := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}
	started, release := make(chan struct{}), make(chan struct{})
	turn := func(yield func(a2a.Event, error) bool) {
		if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
			return
		}
		close(started)
		<-release
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
	}
	done := make(chan []a2a.Event)
	go func() {
		var events []a2a.Event
		for ev, err := range exec.publish(context.Background(), execCtx, turn) {
			if err != nil {
				t.Errorf("publish() error = %v", err)
			}
			events = append(events, ev)
		}
		done <- events
	}()
	<-started
	exec.notes.Add("t1", "rejected git push")

	for _, err := range exec.Cancel(context.Background(), execCtx) {
		if err != nil {
			t.Fatalf("Cancel() error = %v", err)
		}
	}
	progress := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("building")))
	relayed.publish(agentproxy.Claims{ContextID: "c1", TaskID: "t1"}, "coder", progress)
	close(release)

	var texts []string
	for _, ev := range <-done {
		texts = append(texts, a2atext.Message(eventMessage(ev)))
	}
	if diff := cmp.Diff([]string{"", "[coder] building", "rejected git push"}, texts); diff != "" {
		t.Fatalf("events of the execution wrong result (-want +got) diff = %s", diff)
	}
}

func TestFailedExecutionEndsItsFollowers(t *testing.T) {
	t.Parallel()
	bus := chat.NewBus()
	exec := &observedExecutor{bus: bus, notes: agentrun.NewNotes(), approvals: testApprovals(t)}
	execCtx := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}
	events, unsubscribe := bus.Subscribe("t1")
	defer unsubscribe()
	turn := func(yield func(a2a.Event, error) bool) {
		if yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
			yield(nil, errors.New("the agent crashed"))
		}
	}

	for range exec.publish(context.Background(), execCtx, turn) {
	}

	var states []a2a.TaskState
	timeout := time.After(time.Second)
	for {
		ev, ok := events.Next(context.Background(), timeout)
		if !ok {
			break
		}
		state, _ := eventState(ev)
		states = append(states, state)
	}
	if diff := cmp.Diff([]a2a.TaskState{a2a.TaskStateWorking, a2a.TaskStateFailed}, states); diff != "" {
		t.Fatalf("states the followers got wrong result (-want +got) diff = %s", diff)
	}
}

// statusExecutor yields one status update.
type statusExecutor struct {
	state a2a.TaskState
	msg   *a2a.Message
}

func (e statusExecutor) Execute(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		yield(a2a.NewStatusUpdateEvent(execCtx, e.state, e.msg), nil)
	}
}

func (statusExecutor) Cancel(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(func(a2a.Event, error) bool) {}
}

func TestUnattendedQuestionIsAskedAfterExecutionEnds(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{messenger: messengertest.NewMessenger("telegram")})
	linkOwner(t, ts, "telegram:1", "dm1")
	ctx := auth.WithPrincipal(context.Background(), auth.Owner())
	asked := send(t, ts.client(ts.pair("me", auth.RoleOwner)), userText("ask", "", ""))
	contextID := a2a.NewContextID()
	ts.srv.unattended.Add(contextID)
	bus := chat.NewBus()
	exec := &observedExecutor{
		inner:     statusExecutor{state: a2a.TaskStateInputRequired, msg: asked.Status.Message},
		bus:       bus,
		claims:    ts.srv.claims,
		approvals: ts.srv.approvals,
		ends:      newTaskEnds(bus, ts.srv.approvals, ts.srv.unattended),
		notes:     agentrun.NewNotes(),
	}
	execCtx := &a2asrv.ExecutorContext{TaskID: a2a.NewTaskID(), ContextID: contextID, Message: userText("ask", "", "")}

	// a2a-go processes an event after the executor yields it. An answer sent
	// before the execution is done with the event fails as concurrent.
	var result *a2a.Task
	for ev, err := range exec.Execute(ctx, execCtx) {
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		time.Sleep(200 * time.Millisecond)
		if got := ts.ch.Questions(); got != 0 {
			t.Fatalf("questions sent while the execution handles the event = %d, want 0; messages:\n%s", got, ts.ch.Dump())
		}
		u := ev.(*a2a.TaskStatusUpdateEvent)
		result = &a2a.Task{ID: u.TaskID, ContextID: u.ContextID, Status: u.Status}
	}
	exec.Cleanup(ctx, execCtx, result, nil)
	ts.ch.WaitFor(t, "dm1", messengertest.HasQuestion)
}

func TestExecutionEndWakesFollowersOfItsContext(t *testing.T) {
	t.Parallel()
	bus := chat.NewBus()
	exec := &observedExecutor{bus: bus, ends: newTaskEnds(bus, testApprovals(t), &chat.ContextSet{})}
	changed, unsubscribe := bus.SubscribeContext("c1")
	defer unsubscribe()
	other, unsubscribeOther := bus.SubscribeContext("c2")
	defer unsubscribeOther()

	exec.Cleanup(context.Background(), &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}, nil, errors.New("the agent crashed"))

	select {
	case <-changed:
	default:
		t.Fatal("followers of the context were not woken when its execution ended")
	}
	select {
	case <-other:
		t.Fatal("followers of another context were woken")
	default:
	}
}

// lockedBuffer is a log destination safe for concurrent writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Not parallel: it replaces the default logger, which the server logs to.
func TestTaskLifecycleIsLogged(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))

	task := send(t, c, userText("ask", "", ""))
	send(t, c, userText("approve", string(task.ID), task.ContextID))

	var got []string
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "task="+string(task.ID)) && strings.Contains(line, `msg="task `) {
			msg := line[strings.Index(line, `msg="`)+5:]
			got = append(got, msg[:strings.Index(msg, `"`)])
		}
	}
	want := []string{"task received", "task input-required", "task received", "task completed"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("task log wrong result (-want +got) diff = %s", diff)
	}
}

// Not parallel: it replaces the default logger, which the server logs to.
func TestFailedTaskLogsItsReason(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))

	task := send(t, c, userText("crash", "", ""))

	want := `msg="task failed" task=` + string(task.ID)
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, want) {
			if !strings.Contains(line, `reason="the agent stopped unexpectedly; send the message again"`) {
				t.Fatalf("task failed log line = %q, want the reason of the failure", line)
			}
			return
		}
	}
	t.Fatalf("logs = %q, want a line with %q", logs.String(), want)
}

// Not parallel: it replaces the default logger, which the server logs to.
func TestRefusedTaskIsLogged(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	ts := startServer(t, serverOpts{})
	anna := ts.client(ts.pair("anna", auth.RoleMember))
	for range maxCallerExecutions {
		send(t, anna, userText("ask", "", ""))
	}

	if _, err := anna.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: userText("hello", "", "")}); err == nil {
		t.Fatalf("SendMessage() over the limit error = nil, want a refusal")
	}

	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, `msg="task refused"`) && strings.Contains(line, "from=pair:anna") && strings.Contains(line, "unfinished tasks") {
			return
		}
	}
	t.Fatalf("logs = %q, want a task refused line from pair:anna that names the limit", logs.String())
}

// Not parallel: it replaces the default logger, which the server logs to.
func TestCallerLeavingIsNotLoggedAsRefusal(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.SendMessage(ctx, &a2a.SendMessageRequest{Message: userText("slow 1s", "", "")}); err == nil {
		t.Fatalf("SendMessage() error = nil, want the caller's timeout")
	}
	waitFor(t, "the task to complete", func() bool { return strings.Contains(logs.String(), `msg="task completed"`) })

	if strings.Contains(logs.String(), `msg="task refused"`) {
		t.Fatalf("logs = %q, want no task refused line for a task that ran", logs.String())
	}
}

// Not parallel: it replaces the default logger, which the server logs to.
func TestCanceledTaskIsReceivedOnce(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	task := sendAsync(t, c, userText("stall", "", ""))
	waitState(t, c, task.ID, a2a.TaskStateWorking)

	if _, err := c.CancelTask(t.Context(), &a2a.CancelTaskRequest{ID: task.ID}); err != nil {
		t.Fatalf("CancelTask() error = %v", err)
	}
	waitFor(t, "the task to be canceled", func() bool { return strings.Contains(logs.String(), `msg="task canceled" task=`+string(task.ID)) })

	if got := strings.Count(logs.String(), `msg="task received" task=`+string(task.ID)); got != 1 {
		t.Fatalf("task received lines = %d, want 1; logs = %q", got, logs.String())
	}
}

// Not parallel: it changes PATH.
func TestStartReportsOutdatedA2AOnce(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\necho '{\"version\":\"v0.1.0\"}'\n"
	testutil.WriteExecutable(t, filepath.Join(bin, "a2a"), []byte(script))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out lockedBuffer
	startServer(t, serverOpts{out: &out, setupProblems: func(context.Context) []string {
		return []string{"a2a v0.1.0 at " + filepath.Join(bin, "a2a") + " is too old"}
	}})

	got := 0
	for line := range strings.Lines(out.String()) {
		if strings.Contains(line, "a2a v0.1.0") {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("lines about the outdated a2a at start = %d, want 1; output:\n%s", got, out.String())
	}
}

func TestMessageJoinsOnlyItsSendersConversation(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	anna := ts.client(ts.pair("anna", auth.RoleMember))
	ben := ts.client(ts.pair("ben", auth.RoleMember))
	owner := ts.client(ts.pair("me", auth.RoleOwner))
	contextID := send(t, anna, userText("hello", "", "")).ContextID
	tests := []struct {
		name    string
		client  *a2aclient.Client
		wantErr bool
	}{
		{name: "the conversation's user", client: anna},
		{name: "another user", client: ben, wantErr: true},
		{name: "an owner", client: owner},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: userText("hello", "", contextID)})
			if (err != nil) != tc.wantErr {
				t.Fatalf("SendMessage() into anna's conversation error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

func TestOwnerMessageKeepsConversationWithItsUser(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	anna := ts.client(ts.pair("anna", auth.RoleMember))
	ben := ts.client(ts.pair("ben", auth.RoleMember))
	owner := ts.client(ts.pair("me", auth.RoleOwner))
	contextID := send(t, anna, userText("hello", "", "")).ContextID
	send(t, owner, userText("hello", "", contextID))

	if _, err := anna.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: userText("hello", "", contextID)}); err != nil {
		t.Fatalf("SendMessage() by anna after the owner's message error = %v, want nil", err)
	}
	_, err := ben.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: userText("hello", "", contextID)})
	if !errors.Is(err, a2a.ErrUnauthorized) {
		t.Fatalf("SendMessage() by ben error = %v, want %v", err, a2a.ErrUnauthorized)
	}
}

func TestUserApprovalTimesOut(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{timings: func(tm *Timings) { tm.UserQuestionTimeout = time.Second }})
	anna := ts.client(ts.pair("anna", auth.RoleMember))
	task := send(t, anna, userText("ask", "", ""))
	if task.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("task state = %s, want %s", task.Status.State, a2a.TaskStateInputRequired)
	}
	wantResult(t, waitState(t, anna, task.ID, a2a.TaskStateCompleted), a2a.TaskStateCompleted, "Push denied.")
}

func TestAgentMessageOverLimitFailsTask(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{maxAgentMessage: 1 << 20})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	task := send(t, c, userText("flood", "", ""))
	if task.Status.State != a2a.TaskStateFailed {
		task = waitState(t, c, task.ID, a2a.TaskStateFailed)
	}
	if text := a2atext.Message(task.Status.Message); !strings.Contains(text, "the agent sent a message over 1 MiB") {
		t.Fatalf("task status message = %q, want it to say the agent sent a message over 1 MiB", text)
	}
	wantResult(t, send(t, c, userText("hello", "", "")), a2a.TaskStateCompleted, "Hello from fakeacp.")
}

func TestApprovalOfExitedAgentFailsTask(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	task := send(t, c, userText("ask", "", ""))
	if task.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("task state = %s, want %s", task.Status.State, a2a.TaskStateInputRequired)
	}

	if got := send(t, c, userText("crash", "", "")); got.Status.State != a2a.TaskStateFailed {
		t.Fatalf("crash task state = %s, want %s", got.Status.State, a2a.TaskStateFailed)
	}

	failed := waitState(t, c, task.ID, a2a.TaskStateFailed)
	if got, want := a2atext.Message(failed.Status.Message), "the agent stopped unexpectedly; send the message again"; got != want {
		t.Fatalf("task status message = %q, want %q", got, want)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		qs, err := ts.srv.store.UnansweredQuestions(context.Background())
		if err != nil {
			t.Fatalf("UnansweredQuestions() error = %v", err)
		}
		if len(qs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("UnansweredQuestions() = %d questions, want none", len(qs))
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, err := c.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: userText("approve", string(task.ID), task.ContextID)})
	if want := "failed; send the message again without the task ID"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("SendMessage() answering the failed task error = %v, want %q", err, want)
	}
}

func TestApprovalOfExitedAgentWakesFollowersOfItsContext(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	task := send(t, c, userText("ask", "", ""))
	if task.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("task state = %s, want %s", task.Status.State, a2a.TaskStateInputRequired)
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	ts.srv.turns.Wait(ctx)
	changed, unsubscribe := ts.srv.bus.SubscribeContext(task.ContextID)
	defer unsubscribe()

	send(t, c, userText("crash", "", ""))
	waitState(t, c, task.ID, a2a.TaskStateFailed)

	select {
	case <-changed:
	case <-time.After(waitTimeout):
		t.Fatal("followers of the context were not woken when the agent stopped while its task waited for input")
	}
}

func TestApprovalOfStoppedServerFailsTaskAsRestarted(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	token := ts.pair("me", auth.RoleOwner)
	task := send(t, ts.client(token), userText("ask", "", ""))
	if task.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("task state = %s, want %s", task.Status.State, a2a.TaskStateInputRequired)
	}
	root := ts.dir.Root
	ts.stop()

	restarted := startServer(t, serverOpts{dir: root})
	got, err := restarted.client(token).GetTask(context.Background(), &a2a.GetTaskRequest{ID: task.ID})
	if err != nil {
		t.Fatalf("GetTask() error = %v", err)
	}
	if got.Status.State != a2a.TaskStateFailed || !strings.Contains(a2atext.Message(got.Status.Message), "restarted") {
		t.Fatalf("GetTask() = %s %q, want failed by the restart", got.Status.State, a2atext.Message(got.Status.Message))
	}
}

func TestCallerLimitCountsTasksWaitingForApproval(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	anna := ts.client(ts.pair("anna", auth.RoleMember))
	owner := ts.client(ts.pair("me", auth.RoleOwner))
	for range maxCallerExecutions {
		if task := send(t, anna, userText("ask", "", "")); task.Status.State != a2a.TaskStateInputRequired {
			t.Fatalf("task state = %s, want %s", task.Status.State, a2a.TaskStateInputRequired)
		}
	}

	_, err := anna.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: userText("hello", "", "")})
	if !errors.Is(err, a2a.ErrUnauthorized) {
		t.Fatalf("SendMessage() over the limit error = %v, want %v", err, a2a.ErrUnauthorized)
	}
	send(t, owner, userText("hello", "", ""))
}

func TestMessageToConversationWaitingForApprovalIsRefused(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	asked := send(t, c, userText("ask", "", ""))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := c.SendMessage(ctx, &a2a.SendMessageRequest{Message: userText("hello", "", asked.ContextID)})
	if err == nil || !strings.Contains(err.Error(), string(asked.ID)) || !strings.Contains(err.Error(), "git push") {
		t.Fatalf("SendMessage() into a conversation waiting for approval error = %v, want a refusal that names task %s and its approval", err, asked.ID)
	}

	wantResult(t, send(t, c, userText("approve", string(asked.ID), asked.ContextID)), a2a.TaskStateCompleted, "Pushed (allow).")
	wantResult(t, send(t, c, userText("hello", "", asked.ContextID)), a2a.TaskStateCompleted, "Hello from fakeacp.")
}

func TestUserMessageToConversationWaitingForOwnerApprovalIsRefused(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	anna := ts.client(ts.pair("anna", auth.RoleMember))
	owner := ts.client(ts.pair("me", auth.RoleOwner))
	started := send(t, anna, userText("hello", "", ""))
	if asked := send(t, owner, userText("ask", "", started.ContextID)); asked.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("owner's task state = %s, want %s", asked.Status.State, a2a.TaskStateInputRequired)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := anna.SendMessage(ctx, &a2a.SendMessageRequest{Message: userText("hello", "", started.ContextID)})

	if err == nil || !strings.Contains(err.Error(), "waits for the agent's owner") || strings.Contains(err.Error(), "--task-id") {
		t.Fatalf("SendMessage() into a conversation waiting for the owner error = %v, want a refusal that says it waits for the owner", err)
	}
}

func TestObservedExecutorCleanupForgetsUnattendedContextOfEndedTask(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		result  a2a.SendMessageResult
		err     error
		wantHas bool
	}{
		{name: "completed task", result: &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}},
		{name: "failed task", result: &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateFailed}}},
		{name: "execution error", err: context.Canceled},
		{name: "task waiting for input", result: &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateInputRequired}}, wantHas: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			unattended := &chat.ContextSet{}
			unattended.Add("c1")
			unattended.Add("c2")
			bus := chat.NewBus()
			e := &observedExecutor{bus: bus, ends: newTaskEnds(bus, testApprovals(t), unattended), notes: agentrun.NewNotes()}

			e.Cleanup(context.Background(), &a2asrv.ExecutorContext{ContextID: "c1", TaskID: "t1"}, tc.result, tc.err)

			if got := unattended.Has("c1"); got != tc.wantHas {
				t.Fatalf("unattended.Has(c1) = %v, want %v", got, tc.wantHas)
			}
			if !unattended.Has("c2") {
				t.Fatalf("unattended.Has(c2) = false, want true for another context")
			}
		})
	}
}

// askedNotifier counts the questions sent to the owner chat.
type askedNotifier struct {
	asked atomic.Int64
}

func (n *askedNotifier) Ask(context.Context, approvals.Chat, string, store.Question) { n.asked.Add(1) }

func (n *askedNotifier) OwnerChat(context.Context) (approvals.Chat, bool) {
	return approvals.Chat{Messenger: "telegram", Conv: "dm1"}, true
}

func (n *askedNotifier) MarkAnswered(context.Context, string, string, string) {}

func (n *askedNotifier) MarkClosed(context.Context, string) {}

func (n *askedNotifier) Follow(_ context.Context, _ store.Question, _ auth.Principal, deliver func() error) error {
	return deliver()
}

func TestCleanupAsksOnlyTheQuestionOfAnExecution(t *testing.T) {
	t.Parallel()
	asking := func(t *testing.T, metadata map[string]any) *a2a.Task {
		optionSchema := &jsonschema.Schema{Type: "string", OneOf: []*jsonschema.Schema{
			{Const: jsonschema.Ptr[any]("once"), Title: "Allow"}, {Const: jsonschema.Ptr[any]("reject"), Title: "Deny"},
		}}
		part, err := structuredinput.NewSchemaPart("tool1", &jsonschema.Schema{Type: "object", Title: "git push", Properties: map[string]*jsonschema.Schema{"option": optionSchema}})
		if err != nil {
			t.Fatalf("structuredinput.NewSchemaPart() error = %v", err)
		}
		msg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("Run git push?"), part)
		msg.Metadata = metadata
		return &a2a.Task{ID: "t1", ContextID: "c1", Status: a2a.TaskStatus{State: a2a.TaskStateInputRequired, Message: msg}}
	}
	tests := []struct {
		name      string
		message   *a2a.Message
		metadata  map[string]any
		wantAsked int64
	}{
		{name: "execution", message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("push")), wantAsked: 1},
		{name: "cancel"},
		{name: "question of another agent", message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("yes")), metadata: map[string]any{approvals.CallerQuestionKey: "q1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := openTestStore(t)
			notifier := &askedNotifier{}
			svc := approvals.New(approvals.Deps{
				Records:    approvals.NewRecords(approvals.RecordsDeps{Store: st, Tasks: st.Tasks("", func(context.Context) (string, bool, error) { return "", true, nil })}),
				Notifier:   notifier,
				Unattended: func(string) bool { return true },
			})
			bus := chat.NewBus()
			e := &observedExecutor{bus: bus, approvals: svc, ends: newTaskEnds(bus, svc, &chat.ContextSet{}), notes: agentrun.NewNotes()}

			e.Cleanup(context.Background(), &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1", Message: tc.message}, asking(t, tc.metadata), nil)

			if tc.wantAsked > 0 {
				waitFor(t, "the question to be asked", func() bool { return notifier.asked.Load() >= tc.wantAsked })
			}
			time.Sleep(100 * time.Millisecond)
			if got := notifier.asked.Load(); got != tc.wantAsked {
				t.Fatalf("questions asked after Cleanup() = %d, want %d", got, tc.wantAsked)
			}
		})
	}
}

func TestRejectedToolCallIsNotedInTheResult(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		approvals agentdir.ApprovalsConfig
		reply     string
		want      string
	}{
		{name: "rejected by the caller", reply: "deny", want: "Tool call rejected: git push."},
		{name: "denied by deny-tools", approvals: agentdir.ApprovalsConfig{Deny: []string{"execute"}}, want: "Tool call denied by --deny-tools: git push."},
		{name: "approved", reply: "approve"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := startServer(t, serverOpts{configure: func(c *agentdir.Config) { c.Approvals = tc.approvals }})
			c := ts.client(ts.pair("me", auth.RoleOwner))
			task := send(t, c, userText("ask", "", ""))
			if tc.reply != "" {
				task = send(t, c, userText(tc.reply, string(task.ID), task.ContextID))
			}

			if task.Status.State != a2a.TaskStateCompleted {
				t.Fatalf("task state = %s, want %s", task.Status.State, a2a.TaskStateCompleted)
			}
			if got := a2atext.Message(task.Status.Message); got != tc.want {
				t.Fatalf("task status message = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAlwaysAllowsTheRuleInTheConversation(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	asked := send(t, c, userText("ask", "", ""))
	q := question.FromStatus(asked.Status)
	want := []question.Option{{ID: "once", Label: "Allow once"}, {ID: "always", Label: "Always allow git push *"}, {ID: "reject", Label: "Deny"}}
	if q == nil || !cmp.Equal(want, q.Options) {
		t.Fatalf("question = %+v, want the options %v", q, want)
	}

	wantResult(t, send(t, c, userText("always", string(asked.ID), asked.ContextID)), a2a.TaskStateCompleted, "Pushed (allow).")

	wantResult(t, send(t, c, userText("ask", "", asked.ContextID)), a2a.TaskStateCompleted, "Pushed (allow).")
	if other := send(t, c, userText("ask", "", "")); other.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("task in another conversation state = %s, want %s", other.Status.State, a2a.TaskStateInputRequired)
	}
}

func TestAlwaysThatTheTaskDoesNotTakeSavesNoGrant(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	asked := send(t, c, userText("ask", "", ""))

	if _, err := c.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: userText("always", string(asked.ID), a2a.NewContextID())}); err == nil {
		t.Fatalf("SendMessage() of always with another context ID error = nil, want an error")
	}
	wantResult(t, send(t, c, userText("reject", string(asked.ID), asked.ContextID)), a2a.TaskStateCompleted, "Push denied.")

	if next := send(t, c, userText("ask", "", asked.ContextID)); next.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("next task in the conversation state = %s, want %s", next.Status.State, a2a.TaskStateInputRequired)
	}
}

func TestReplyToBusyTaskNamesTheTask(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		start string
		first string
		reply string
		want  string
	}{
		{name: "follow-up to a working task", start: "slow", reply: "hello", want: "is still working on an earlier message; check it with `a2a task get -a {url} {task}`, and once it is done, continue with `a2a send -a {url} --context-id {context}`"},
		{name: "answer that loses to another answer", start: "ask slow", first: "once", reply: "always", want: "already got an answer to this question; see where it stands with `a2a task get -a {url} {task}`"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := startServer(t, serverOpts{})
			c := ts.client(ts.pair("me", auth.RoleOwner))
			task := sendAsync(t, c, userText(tc.start, "", ""))
			if tc.first != "" {
				task = waitState(t, c, task.ID, a2a.TaskStateInputRequired)
				ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
				defer cancel()
				ts.srv.turns.Wait(ctx)
				sendAsync(t, c, userText(tc.first, string(task.ID), task.ContextID))
			}

			_, err := c.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: userText(tc.reply, string(task.ID), task.ContextID)})

			want := strings.NewReplacer("{task}", string(task.ID), "{context}", task.ContextID, "{url}", ts.localURL()).Replace(tc.want)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("SendMessage() to the busy task error = %v, want it to say %q", err, want)
			}
		})
	}
}

func TestNewTaskInConversationWaitingForAnswerNamesTheAnswer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		hops    int
		wantURL string
	}{
		{name: "person", wantURL: "{url}"},
		{name: "agent", hops: 1, wantURL: "<agent URL>"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := startServer(t, serverOpts{})
			c := ts.client(ts.pair("me", auth.RoleOwner))
			asked := send(t, c, userText("ask", "", ""))
			ctx := context.Background()
			if tc.hops > 0 {
				ctx = a2aclient.AttachServiceParams(ctx, a2aclient.ServiceParams{auth.HeaderHops: {strconv.Itoa(tc.hops)}})
			}

			_, err := c.SendMessage(ctx, &a2a.SendMessageRequest{Message: userText("hello", "", asked.ContextID)})

			url := strings.ReplaceAll(tc.wantURL, "{url}", ts.localURL())
			want := fmt.Sprintf("answer it first with one of once, always, reject, as in `a2a send -a %s --task-id %s once`", url, asked.ID)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("SendMessage() in the waiting conversation error = %v, want it to say %q", err, want)
			}
		})
	}
}

func TestDataPartReplyToApproval(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		data          map[string]any
		otherQuestion bool
		wantState     a2a.TaskState
		want          string
	}{
		{name: "untagged option", data: map[string]any{"option": "once"}, wantState: a2a.TaskStateCompleted, want: "Pushed (allow)."},
		{name: "unknown option", data: map[string]any{"option": "maybe"}, wantState: a2a.TaskStateInputRequired, want: `I couldn't use the reply "maybe"`},
		{name: "no option", data: map[string]any{"answer": "yes"}, wantState: a2a.TaskStateInputRequired, want: `I couldn't use the reply: its data has no "option" field`},
		{name: "structured input for another question", data: map[string]any{"option": "once"}, otherQuestion: true, wantState: a2a.TaskStateInputRequired, want: "I couldn't use the reply: it answers another question"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := startServer(t, serverOpts{})
			c := ts.client(ts.pair("me", auth.RoleOwner))
			asked := send(t, c, userText("ask", "", ""))
			part := a2a.NewDataPart(tc.data)
			if tc.otherQuestion {
				var err error
				if part, err = structuredinput.NewResponsePart("earlier-question", tc.data); err != nil {
					t.Fatalf("structuredinput.NewResponsePart() error = %v", err)
				}
			}
			msg := a2a.NewMessage(a2a.MessageRoleUser, part)
			msg.TaskID, msg.ContextID = asked.ID, asked.ContextID

			got := send(t, c, msg)

			if got.Status.State != tc.wantState {
				t.Fatalf("task state = %s (%s), want %s", got.Status.State, a2atext.Message(got.Status.Message), tc.wantState)
			}
			text := a2atext.Result(got)
			if tc.wantState == a2a.TaskStateInputRequired {
				text = a2atext.Message(got.Status.Message)
			}
			if !strings.Contains(text, tc.want) {
				t.Fatalf("task text = %q, want it to contain %q", text, tc.want)
			}
		})
	}
}

func TestVoiceNoteReplyToApproval(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	asked := send(t, c, userText("ask", "", ""))
	msg := a2a.NewMessage(a2a.MessageRoleUser, voiceNote())
	msg.TaskID, msg.ContextID = asked.ID, asked.ContextID

	got := send(t, c, msg)

	if got.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("task state = %s (%s), want %s", got.Status.State, a2atext.Message(got.Status.Message), a2a.TaskStateInputRequired)
	}
	const want = "A voice note can't answer this question, so it still waits for an answer. Reply with one of: once, always (allows git push * in this conversation), reject."
	if text := a2atext.Message(got.Status.Message); !strings.Contains(text, want) {
		t.Fatalf("task text = %q, want it to contain %q", text, want)
	}
}

func TestRefusedRepliesLeadTheQuestion(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	asked := send(t, c, userText("ask", "", ""))
	askedText := asked.Status.Message.Parts[0].Text()

	send(t, c, userText("maybe", string(asked.ID), asked.ContextID))
	got := send(t, c, userText("nope", string(asked.ID), asked.ContextID))

	want := `I couldn't use the reply "nope": it isn't one of the options, so the question still waits for an answer. Reply with one of: once, always (allows git push * in this conversation), reject.` + "\n" + askedText
	if diff := cmp.Diff(want, got.Status.Message.Parts[0].Text()); diff != "" {
		t.Fatalf("question asked again wrong text (-want +got) diff = %s", diff)
	}
	if diff := cmp.Diff(len(asked.Status.Message.Parts), len(got.Status.Message.Parts)); diff != "" {
		t.Fatalf("question asked again wrong number of parts (-want +got) diff = %s", diff)
	}
}

func numberedAnswer(task *a2a.Task, option string, seq int) *a2a.Message {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewDataPart(map[string]any{"option": option, "seq": seq}))
	msg.TaskID, msg.ContextID = task.ID, task.ContextID
	return msg
}

func TestNumberedAnswerAnswersOnlyItsQuestion(t *testing.T) {
	t.Parallel()
	type answer struct {
		option string
		seq    int
	}
	tests := []struct {
		name         string
		answers      []answer
		wantQuestion string
		wantText     string
	}{
		{
			name:         "repeated answer to an answered question",
			answers:      []answer{{"once", 1}, {"once", 1}},
			wantQuestion: "t3",
			wantText:     "it answers question 1 of this task, which was already answered",
		},
		{
			name:         "repeated always to an answered question",
			answers:      []answer{{"once", 1}, {"always", 1}},
			wantQuestion: "t3",
			wantText:     "it answers question 1 of this task, which was already answered",
		},
		{
			name:         "answer to a question not asked yet",
			answers:      []answer{{"once", 2}},
			wantQuestion: "t2",
			wantText:     "it answers question 2 of this task, which the task hasn't asked",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := startServer(t, serverOpts{})
			c := ts.client(ts.pair("me", auth.RoleOwner))
			task := send(t, c, userText("ask twice", "", ""))
			for _, a := range tc.answers {
				task = send(t, c, numberedAnswer(task, a.option, a.seq))
			}

			q := question.FromStatus(task.Status)
			if q == nil || q.ID != tc.wantQuestion {
				t.Fatalf("task status = %s (%s), want question %s to wait", task.Status.State, a2atext.Message(task.Status.Message), tc.wantQuestion)
			}
			if text := a2atext.Message(task.Status.Message); !strings.Contains(text, tc.wantText) {
				t.Fatalf("task status text = %q, want it to contain %q", text, tc.wantText)
			}
			grants, err := ts.srv.store.ToolGrants(t.Context(), task.ContextID, "pair:me")
			if err != nil {
				t.Fatalf("ToolGrants() error = %v", err)
			}
			if len(grants) != 0 {
				t.Fatalf("ToolGrants() = %q, want none: no answer chose always for an open question", grants)
			}
		})
	}
}

func TestQuestionsOfATaskAreNumbered(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	seqOf := func(task *a2a.Task) int {
		t.Helper()
		q := question.FromStatus(task.Status)
		if q == nil {
			t.Fatalf("task status = %s (%s), want a question", task.Status.State, a2atext.Message(task.Status.Message))
		}
		return q.Seq
	}

	task := send(t, c, userText("ask twice", "", ""))
	first := seqOf(task)
	refused := seqOf(send(t, c, userText("aprove", string(task.ID), task.ContextID)))
	second := seqOf(send(t, c, userText("approve", string(task.ID), task.ContextID)))

	if diff := cmp.Diff([]int{1, 1, 2}, []int{first, refused, second}); diff != "" {
		t.Fatalf("question numbers of the first question, its refused reply and the second question wrong result (-want +got) diff = %s", diff)
	}
}

func TestConcurrentNumberedAnswersAnswerTheQuestionOnce(t *testing.T) {
	t.Parallel()
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))
	task := send(t, c, userText("ask twice", "", ""))

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = c.SendMessage(t.Context(), &a2a.SendMessageRequest{Message: numberedAnswer(task, "once", 1)})
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !a2aerr.ExecutionInProgress(err) {
			t.Fatalf("SendMessage() error = %v, want nil or an answer in progress", err)
		}
	}

	waiting := waitState(t, c, task.ID, a2a.TaskStateInputRequired)
	if q := question.FromStatus(waiting.Status); q == nil || q.ID != "t3" {
		t.Fatalf("task status = %s (%s), want the second question to wait", waiting.Status.State, a2atext.Message(waiting.Status.Message))
	}
	wantResult(t, send(t, c, numberedAnswer(task, "reject", 2)), a2a.TaskStateCompleted, "Pushed twice (allow, deny).")
}

// Not parallel: it replaces the default logger, which the server logs to.
func TestApprovalAnswersAreLogged(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	ts := startServer(t, serverOpts{})
	c := ts.client(ts.pair("me", auth.RoleOwner))

	answered := send(t, c, userText("ask", "", ""))
	send(t, c, userText("always", string(answered.ID), answered.ContextID))
	granted := send(t, c, userText("ask", "", answered.ContextID))
	waiting := send(t, c, userText("ask", "", ""))
	if err := ts.srv.rt.Update(func(c *agentdir.Config) error { c.Approvals.Deny = []string{"execute"}; return nil }); err != nil {
		t.Fatalf("Runtime.Update() error = %v", err)
	}
	if err := ts.srv.answerWaiting(context.Background(), nil); err != nil {
		t.Fatalf("answerWaiting() error = %v", err)
	}
	denied := send(t, c, userText("ask", "", ""))
	if got := a2atext.Message(waitState(t, c, waiting.ID, a2a.TaskStateCompleted).Status.Message); got != "Tool call denied by --deny-tools: git push." {
		t.Fatalf("status message of the waiting task = %q, want the deny rule noted", got)
	}

	for _, want := range []string{
		fmt.Sprintf(`msg="approval answered" task=%s by=pair:me kind=execute option=always`, answered.ID),
		fmt.Sprintf(`msg="tool calls allowed for the conversation" task=%s context=%s rule="command:git ..." user=pair:me by=pair:me`, answered.ID, answered.ContextID),
		fmt.Sprintf(`msg="approval answered by a grant of the conversation" task=%s rule="command:git ..." kind=execute user=pair:me option=once`, granted.ID),
		fmt.Sprintf(`msg="approval answered by a rule" task=%s rule=execute kind=execute option=reject`, denied.ID),
		fmt.Sprintf(`msg="approval answered by a rule" task=%s rule=execute kind=execute option=reject`, waiting.ID),
		fmt.Sprintf(`msg="approval answered" task=%s by=deny-tools kind=execute option=reject`, waiting.ID),
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("logs have no line with %q; logs:\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "git push *") {
		t.Fatalf("logs name the command of a grant; logs:\n%s", logs.String())
	}
}

func TestObservedExecutorCountsTurnUntilCleanup(t *testing.T) {
	t.Parallel()
	turns := &turncount.Count{}
	bus, service := chat.NewBus(), testApprovals(t)
	e := &observedExecutor{bus: bus, ends: newTaskEnds(bus, service, &chat.ContextSet{}), notes: agentrun.NewNotes(), approvals: service, turns: turns}
	execCtx := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1"}
	completed := func(yield func(a2a.Event, error) bool) {
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
	}
	for _, err := range e.observe(t.Context(), execCtx, completed) {
		if err != nil {
			t.Fatalf("observe() error = %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	turns.Wait(ctx)
	if ctx.Err() == nil {
		t.Fatalf("turns.Wait() returned after the last event, want it to wait for Cleanup, which a2a-go calls once it stored the event")
	}

	e.Cleanup(t.Context(), execCtx, &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}, nil)
	e.Cleanup(t.Context(), execCtx, &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}, nil)
	e.Cleanup(t.Context(), &a2asrv.ExecutorContext{TaskID: "t2", ContextID: "c2"}, nil, errors.New("setup failed"))
	turns.Wait(t.Context())

	turns.Add()
	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	turns.Wait(ctx)
	if ctx.Err() == nil {
		t.Fatalf("turns.Wait() returned while a turn is counted, want extra Cleanup calls to leave the count alone")
	}
	turns.Done()
}

func TestExplainFailure(t *testing.T) {
	t.Parallel()
	const (
		opencodeHint = "; choose another model with `a2a-serve config set --model <provider/model> --restart`"
		claudeHint   = "; choose another model with `a2a-serve config set --model <model> --restart`"
	)
	opencode := &agentdir.Config{Harness: "opencode", Model: "google/gemini-old", Secrets: []string{"GEMINI_API_KEY"}}
	tests := []struct {
		name     string
		cfg      *agentdir.Config
		granted  []string
		reported string
		want     string
	}{
		{name: "agent exited", cfg: opencode, reported: "acp agent error: acp agent exited", want: "the agent stopped unexpectedly; send the message again"},
		{name: "agent exited during an answer", cfg: opencode, reported: "forwarding answer to acp agent: acp agent exited", want: "the agent stopped unexpectedly; send the message again"},
		{
			name: "sandbox without the key", cfg: opencode, granted: []string{"GITHUB_TOKEN"}, reported: `configuring acp session: Invalid params: setting "model": model not found: google/x (code -32602)`,
			want: "The owner hasn't given this agent a model key. The agent reported: the agent failed: setting \"model\": model not found: google/x",
		},
		{
			name: "claude without the key in its sandbox", cfg: &agentdir.Config{Harness: "claude", Secrets: []string{"ANTHROPIC_API_KEY"}}, granted: []string{"GITHUB_TOKEN"},
			reported: "Invalid API key · Please run /login",
			want:     "The owner hasn't given this agent a model key. The agent reported: Invalid API key · Please run /login",
		},
		{name: "claude with its key", cfg: &agentdir.Config{Harness: "claude", Secrets: []string{"ANTHROPIC_API_KEY"}}, granted: []string{"ANTHROPIC_API_KEY"}, reported: "Invalid API key · Please run /login", want: "Invalid API key · Please run /login"},
		{
			name: "unknown model", cfg: opencode, granted: []string{"GEMINI_API_KEY"}, reported: `configuring acp session: Invalid params: setting "model": model not found: google/x (code -32602)`,
			want: `the agent failed: setting "model": model not found: google/x` + opencodeHint,
		},
		{
			name: "retired model of a provider", cfg: opencode, granted: []string{"GEMINI_API_KEY"}, reported: "acp agent error: Internal error: models/gemini-2.5-flash is not found for API version v1beta (code -32603)",
			want: "the agent failed: models/gemini-2.5-flash is not found for API version v1beta" + opencodeHint,
		},
		{name: "model that does not exist", cfg: opencode, granted: []string{"GEMINI_API_KEY"}, reported: "The model `gpt-old` does not exist", want: "The model `gpt-old` does not exist" + opencodeHint},
		{
			name: "anthropic not found error", cfg: &agentdir.Config{Harness: "claude"}, reported: `{"type":"error","error":{"type":"not_found_error","message":"model: claude-old"}}`,
			want: `{"type":"error","error":{"type":"not_found_error","message":"model: claude-old"}}` + claudeHint,
		},
		{
			name: "provider without a key", cfg: &agentdir.Config{Harness: "opencode", Model: "google/gemini-old"}, reported: "model not found: google/gemini-old",
			want: "no key for provider google: set one with `a2a-serve config set --secret GOOGLE_GENERATIVE_AI_API_KEY --restart`; the agent reported: model not found: google/gemini-old",
		},
		{name: "agent that takes its model in its command", cfg: &agentdir.Config{Harness: "acp"}, reported: "model not found: x", want: "model not found: x"},
		{
			name: "copilot without a token", cfg: &agentdir.Config{Harness: "copilot"}, reported: "creating acp session: Authentication required (code -32000)",
			want: "the agent failed: creating acp session: Authentication required; give the agent a GitHub token with the Copilot Requests permission: `a2a-serve config set --secret COPILOT_GITHUB_TOKEN --restart`",
		},
		{
			name: "copilot with a token it refuses", cfg: &agentdir.Config{Harness: "copilot", Secrets: []string{"GH_TOKEN"}}, granted: []string{"GH_TOKEN"}, reported: "creating acp session: Authentication required (code -32000)",
			want: "the agent failed: creating acp session: Authentication required; give the agent a GitHub token with the Copilot Requests permission: `a2a-serve config set --secret COPILOT_GITHUB_TOKEN --restart`",
		},
		{
			name: "copilot with its own model provider", cfg: &agentdir.Config{Harness: "copilot", Env: []string{"COPILOT_PROVIDER_BASE_URL=http://m/v1"}}, reported: "creating acp session: Authentication required (code -32000)",
			want: "the agent failed: creating acp session: Authentication required",
		},
		{
			name: "copilot without the token in its sandbox", cfg: &agentdir.Config{Harness: "copilot", Secrets: []string{"GH_TOKEN"}}, reported: "creating acp session: Authentication required (code -32000)",
			want: "The owner hasn't given this agent a model key. The agent reported: the agent failed: creating acp session: Authentication required",
		},
		{
			name: "agy without a key", cfg: &agentdir.Config{Harness: "agy"}, reported: "creating acp session: Authentication required (code -32000)",
			want: "the agent failed: creating acp session: Authentication required; give the agent a Gemini API key: `a2a-serve config set --secret GEMINI_API_KEY --restart`",
		},
		{
			name: "agy with an unknown model", cfg: &agentdir.Config{Harness: "agy", Model: "gemini-old"}, reported: `configuring acp session: setting "model": Unknown model ID: gemini-old (code -32602)`,
			want: `the agent failed: setting "model": Unknown model ID: gemini-old` + claudeHint,
		},
		{name: "missing file named after a model", cfg: opencode, reported: "file not found: src/model.go", want: "file not found: src/model.go"},
		{name: "missing model file", cfg: opencode, reported: "src/model.go: not found", want: "src/model.go: not found"},
		{name: "other failure", cfg: opencode, reported: "the agent reached its token limit", want: "the agent reached its token limit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := explainFailure(tc.cfg, tc.granted, tc.reported); got != tc.want {
				t.Fatalf("explainFailure(%q) = %q, want %q", tc.reported, got, tc.want)
			}
		})
	}
}

func TestCopilotTakesCommandsOnlyFromTheOwner(t *testing.T) {
	t.Parallel()
	member := auth.Principal{ID: "anna", Role: auth.RoleMember}
	tests := []struct {
		name    string
		harness string
		caller  auth.Principal
		text    string
		want    []string
	}{
		{name: "copilot command of a member", harness: "copilot", caller: member, text: "/allow-all on", want: []string{callerTextNote, "/allow-all on"}},
		{name: "copilot command after spaces", harness: "copilot", caller: member, text: "  /add-dir /", want: []string{callerTextNote, "  /add-dir /"}},
		{name: "copilot command of the owner", harness: "copilot", caller: auth.Owner(), text: "/compact", want: []string{"/compact"}},
		{name: "copilot command after a byte order mark", harness: "copilot", caller: member, text: "\ufeff/allow-all on", want: []string{callerTextNote, "\ufeff/allow-all on"}},
		{name: "copilot message of a member", harness: "copilot", caller: member, text: "fix the build", want: []string{callerTextNote, "fix the build"}},
		{name: "opencode command of a member", harness: "opencode", caller: member, text: "/allow-all on", want: []string{"/allow-all on"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := auth.WithPrincipal(context.Background(), tc.caller)
			execCtx := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1", Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(tc.text))}
			got := withPlainCommands(ctx, tc.harness, execCtx)
			var texts []string
			for _, p := range got.Message.Parts {
				texts = append(texts, p.Text())
			}
			if diff := cmp.Diff(tc.want, texts); diff != "" {
				t.Fatalf("withPlainCommands() parts wrong result (-want +got) diff = %s", diff)
			}
			if tc.text != execCtx.Message.Parts[0].Text() || len(execCtx.Message.Parts) != 1 {
				t.Fatalf("withPlainCommands() changed the caller's message to %v, want it kept", execCtx.Message.Parts)
			}
		})
	}
}

// promptExecutor records the message of the turn it runs.
type promptExecutor struct {
	got *a2a.Message
}

func (e *promptExecutor) Execute(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	e.got = execCtx.Message
	return eventsOf(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil))
}

func (e *promptExecutor) Cancel(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return eventsOf()
}

func TestMessageWithoutContentReachesAgentAsSent(t *testing.T) {
	t.Parallel()
	member := auth.Principal{ID: "anna", Role: auth.RoleMember}
	tests := []struct {
		name    string
		harness string
		caller  auth.Principal
		part    *a2a.Part
	}{
		{name: "empty text of the owner", harness: "opencode", caller: auth.Owner(), part: a2a.NewTextPart("")},
		{name: "empty file of the owner", harness: "opencode", caller: auth.Owner(), part: a2a.NewRawPart(nil)},
		{name: "empty url of the owner", harness: "opencode", caller: auth.Owner(), part: a2a.NewFileURLPart("", "")},
		{name: "empty text of a copilot member", harness: "copilot", caller: member, part: a2a.NewTextPart("")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inner := &promptExecutor{}
			e := &observedExecutor{
				inner:   inner,
				claims:  newTestCallClaims(t, agentrun.Bridge{Socket: "/tmp/h.sock"}),
				harness: func() string { return tc.harness },
			}
			msg := a2a.NewMessage(a2a.MessageRoleUser, tc.part)
			execCtx := &a2asrv.ExecutorContext{TaskID: "t1", ContextID: "c1", Message: msg}
			for _, err := range e.agentTurn(auth.WithPrincipal(context.Background(), tc.caller), execCtx) {
				if err != nil {
					t.Fatalf("observedExecutor.agentTurn() error = %v", err)
				}
			}
			if inner.got != msg {
				t.Fatalf("observedExecutor.agentTurn() prompt parts = %v, want the caller's message as sent", inner.got.Parts)
			}
		})
	}
}
