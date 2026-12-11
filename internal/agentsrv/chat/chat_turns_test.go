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

package chat

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/a2aproject/a2a-serve/internal/a2atext"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/approvals"
	"github.com/a2aproject/a2a-serve/internal/auth"
	"github.com/a2aproject/a2a-serve/internal/messenger"
	"github.com/a2aproject/a2a-serve/internal/messenger/messengertest"
	"github.com/a2aproject/a2a-serve/internal/pairings"
	"github.com/a2aproject/a2a-serve/internal/question"
	"github.com/a2aproject/a2a-serve/internal/store"
)

const (
	// testGuestFiles is the budget of guests' files in tests.
	testGuestFiles    = 1 << 10
	agentReply        = "Hello from the agent."
	serverStoppedText = "The server stopped before this task finished. Send the message again."
)

type senderCall struct {
	req       *a2a.SendMessageRequest
	caller    auth.Principal
	inProcess bool
	groupChat bool
}

// fakeTurnSender records what ChatTurns asks the agent to do and answers
// with scripted events.
type fakeTurnSender struct {
	// reply returns the events the agent streams for a request.
	reply     func(*a2a.SendMessageRequest) []a2a.Event
	streamErr error
	// hold, if set, keeps a stream from yielding until it is closed.
	hold chan struct{}
	// stopped ends a held stream with a failed status, as the server's
	// executor ends the turns when the server stops.
	stopped <-chan struct{}
	// stoppedOutput is what a stopped turn streams before it ends.
	stoppedOutput []a2a.Event
	// turnEnd, if set, delays the end of a stopped turn until it is
	// closed, as on a busy server.
	turnEnd   chan struct{}
	sendErr   error
	cancelErr error

	streams chan senderCall
	sends   chan senderCall
	cancels chan *a2a.CancelTaskRequest
}

func newFakeTurnSender() *fakeTurnSender {
	return &fakeTurnSender{
		reply: func(*a2a.SendMessageRequest) []a2a.Event {
			return []a2a.Event{a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(agentReply))}
		},
		streams: make(chan senderCall, 32),
		sends:   make(chan senderCall, 32),
		cancels: make(chan *a2a.CancelTaskRequest, 32),
	}
}

func callOf(ctx context.Context, req *a2a.SendMessageRequest) senderCall {
	caller, _ := auth.Caller(ctx)
	return senderCall{req: req, caller: caller, inProcess: auth.IsInProcess(ctx), groupChat: auth.IsGroupChat(ctx)}
}

func (s *fakeTurnSender) SendMessage(ctx context.Context, req *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	s.sends <- callOf(ctx, req)
	return nil, s.sendErr
}

func (s *fakeTurnSender) SendStreamingMessage(ctx context.Context, req *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	s.streams <- callOf(ctx, req)
	return func(yield func(a2a.Event, error) bool) {
		if s.hold != nil {
			select {
			case <-s.hold:
			case <-s.stopped:
				for _, ev := range s.stoppedOutput {
					if !yield(ev, nil) {
						return
					}
				}
				if s.turnEnd != nil {
					select {
					case <-s.turnEnd:
					case <-ctx.Done():
						return
					}
				}
				msg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(serverStoppedText))
				yield(&a2a.TaskStatusUpdateEvent{TaskID: "stopped", ContextID: req.Message.ContextID, Status: a2a.TaskStatus{State: a2a.TaskStateFailed, Message: msg}}, nil)
				return
			case <-ctx.Done():
				return
			}
		}
		if s.streamErr != nil {
			yield(nil, s.streamErr)
			return
		}
		for _, ev := range s.reply(req) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

// turnsEnded waits for the stopped turns to end, as the server does.
func (s *fakeTurnSender) turnsEnded(ctx context.Context) {
	if s.turnEnd == nil {
		return
	}
	select {
	case <-s.turnEnd:
	case <-ctx.Done():
	}
}

func (s *fakeTurnSender) CancelTask(_ context.Context, req *a2a.CancelTaskRequest) (*a2a.Task, error) {
	s.cancels <- req
	return nil, s.cancelErr
}

func (s *fakeTurnSender) nextStream(t *testing.T) senderCall {
	t.Helper()
	select {
	case call := <-s.streams:
		return call
	case <-time.After(waitTimeout):
		t.Fatal("SendStreamingMessage() was not called")
		return senderCall{}
	}
}

func (s *fakeTurnSender) nextSend(t *testing.T) senderCall {
	t.Helper()
	select {
	case call := <-s.sends:
		return call
	case <-time.After(waitTimeout):
		t.Fatal("SendMessage() was not called")
		return senderCall{}
	}
}

func (s *fakeTurnSender) nextCancel(t *testing.T) *a2a.CancelTaskRequest {
	t.Helper()
	select {
	case req := <-s.cancels:
		return req
	case <-time.After(waitTimeout):
		t.Fatal("CancelTask() was not called")
		return nil
	}
}

// wantIdle fails if the agent is asked to do anything soon.
func (s *fakeTurnSender) wantIdle(t *testing.T) {
	t.Helper()
	select {
	case call := <-s.streams:
		t.Fatalf("SendStreamingMessage(%s) called, want no call", sentMessageOf(call.req.Message).Text)
	case call := <-s.sends:
		t.Fatalf("SendMessage(%s) called, want no call", sentMessageOf(call.req.Message).Text)
	case req := <-s.cancels:
		t.Fatalf("CancelTask(%s) called, want no call", req.ID)
	case <-time.After(20 * time.Millisecond):
	}
}

// sentMessage is what the tests check of a message sent to the agent.
type sentMessage struct {
	ID        string
	ContextID string
	TaskID    a2a.TaskID
	Text      string
	Metadata  map[string]any
}

func sentMessageOf(m *a2a.Message) sentMessage {
	return sentMessage{ID: m.ID, ContextID: m.ContextID, TaskID: m.TaskID, Text: a2atext.Parts(m.Parts), Metadata: m.Metadata}
}

// turnsFixture is a ChatTurns that has a linked owner in conversation dm1
// of the messenger fake.
type turnsFixture struct {
	*chatFixture
	ch         *messengertest.Messenger
	sender     *fakeTurnSender
	unattended *ContextSet
	turns      *ChatTurns
	cfg        atomic.Pointer[agentdir.Config]
}

func newTurnsFixture(t *testing.T) *turnsFixture {
	t.Helper()
	return newTurnsFixtureWith(t, auth.Policy{}, fakeBudget{})
}

// fakeBudget refuses every message of a guest caller with err.
type fakeBudget struct{ err error }

func (b fakeBudget) CheckRate(auth.Principal) error { return b.err }

// newTurnsFixtureWith is newTurnsFixture with an access policy and a budget
// of guests.
func newTurnsFixtureWith(t *testing.T, policy auth.Policy, budget Budget) *turnsFixture {
	t.Helper()
	ch := messengertest.NewMessenger("fake")
	fx := newChatFixture(t, "", ch)
	sender := newFakeTurnSender()
	sender.stopped = fx.ctx.Done()
	unattended := &ContextSet{}
	tf := &turnsFixture{chatFixture: fx, ch: ch, sender: sender, unattended: unattended}
	tf.cfg.Store(&agentdir.Config{Name: "coder"})
	config := tf.cfg.Load
	svc := approvals.New(approvals.Deps{
		Records:      fx.records,
		Sender:       sender,
		Notifier:     fx.chat,
		Unattended:   unattended.Has,
		Guest:        func(context.Context, string) bool { return false },
		GuestTimeout: fx.timings.GuestQuestionTimeout,
		Config:       config,
	})
	turns := NewChatTurns(ChatTurnsDeps{
		Store:      fx.store,
		Tasks:      fx.tasks,
		Chain:      &auth.Chain{Store: fx.store, Policy: func() auth.Policy { return policy }},
		Pairings:   pairings.New(pairings.Deps{Store: fx.store}),
		Approvals:  svc,
		Chat:       fx.chat,
		Supervisor: fx.supervisor,
		Queue:      fx.queue,
		Sender:     sender,
		Bus:        fx.bus,
		Unattended: unattended,
		Budget:     budget,
		GuestFiles: NewGuestFiles(testGuestFiles, testGuestFiles/2, 100*time.Millisecond),
		Posted:     &PostedTurns{},
		Config:     config,
		TurnsEnded: sender.turnsEnded,
	})
	turns.Start(fx.ctx)
	t.Cleanup(func() {
		fx.cancel()
		ctx, stop := context.WithTimeout(context.Background(), waitTimeout)
		defer stop()
		if err := turns.Wait(ctx); err != nil {
			t.Errorf("ChatTurns.Wait() error = %v", err)
		}
	})
	fx.link(t, linkSpec{pairing: auth.LocalPairing, messenger: "fake", identity: "telegram:1", conv: "dm1"})
	tf.turns = turns
	return tf
}

func (fx *turnsFixture) setContext(t *testing.T, conv, contextID string) {
	t.Helper()
	if err := fx.store.SetContext(fx.ctx, "fake", conv, contextID); err != nil {
		t.Fatalf("SetContext() error = %v", err)
	}
}

func (fx *turnsFixture) contextOf(t *testing.T, conv string) string {
	t.Helper()
	id, err := fx.store.ContextOf(fx.ctx, "fake", conv)
	if err != nil {
		t.Fatalf("ContextOf() error = %v", err)
	}
	return id
}

// askPendingQuestion makes the task t1 of context c1 wait for the answer to
// a question that was sent to chat conv, which is the conversation of c1.
func (fx *turnsFixture) askPendingQuestion(t *testing.T, conv string, state a2a.TaskState) store.Question {
	t.Helper()
	fx.putTask(t, "t1", "c1", state)
	fx.setContext(t, conv, "c1")
	rec := fx.newQuestion(t, "t1", "c1", auth.OwnerID)
	fx.chat.Ask(fx.ctx, approvals.Chat{Messenger: "fake", Conv: messenger.ConvKey(conv)}, "coder asks", rec)
	return rec
}

// askInDM1 sends the question of task taskID of context contextID to chat
// dm1, as the owner chat gets it, and returns it with the ID of its message.
func (fx *turnsFixture) askInDM1(t *testing.T, taskID a2a.TaskID, contextID string) (store.Question, string) {
	t.Helper()
	fx.putTask(t, taskID, contextID, a2a.TaskStateInputRequired)
	rec := fx.newQuestion(t, taskID, contextID, auth.OwnerID)
	fx.chat.Ask(fx.ctx, approvals.Chat{Messenger: "fake", Conv: "dm1"}, "coder asks", rec)
	ref, _ := fx.ch.WaitFor(t, "dm1", func(m messenger.Outbound) bool { return m.Question != nil && m.Question.ID == rec.ID })
	return rec, ref
}

func (fx *turnsFixture) question(t *testing.T, id string) store.Question {
	t.Helper()
	rec, err := fx.store.QuestionByID(fx.ctx, id)
	if err != nil {
		t.Fatalf("QuestionByID() error = %v", err)
	}
	return rec
}

func (fx *turnsFixture) wantNoPendingQuestion(t *testing.T, conv string) {
	t.Helper()
	if ids, err := fx.store.PendingQuestions(fx.ctx, "fake", conv); err != nil || len(ids) != 0 {
		t.Fatalf("PendingQuestions() = %q, %v, want none", ids, err)
	}
}

func partsJSON(t *testing.T, m *a2a.Message) string {
	t.Helper()
	b, err := json.Marshal(m.Parts)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return string(b)
}

func TestChatTurnsStreamsMessageOfLinkedSender(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	in := fx.ch.Message("telegram:1", "dm1", "hello")
	in.Name = "Anna"

	fx.ch.Deliver(in)

	call := fx.sender.nextStream(t)
	want := sentMessage{
		ID:        "fake:" + in.MessageID,
		ContextID: fx.contextOf(t, "dm1"),
		Text:      "hello",
		Metadata:  map[string]any{"messenger": "fake", "identity": "telegram:1", "sender": "Anna"},
	}
	if want.ContextID == "" {
		t.Fatal("ContextOf() = \"\", want the context of the conversation")
	}
	if diff := cmp.Diff(want, sentMessageOf(call.req.Message)); diff != "" {
		t.Fatalf("SendStreamingMessage() message wrong result (-want +got) diff = %s", diff)
	}
	if call.req.Message.Role != a2a.MessageRoleUser {
		t.Errorf("SendStreamingMessage() message role = %v, want %v", call.req.Message.Role, a2a.MessageRoleUser)
	}
	if !call.caller.IsOwner() || !call.inProcess {
		t.Errorf("SendStreamingMessage() caller = %+v, in process = %v, want the owner in process", call.caller, call.inProcess)
	}
	fx.ch.WaitFor(t, "dm1", messengertest.HasText(agentReply))
}

func TestChatTurnsKeepsContextUntilNewConversation(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	var contexts []string
	hello := func() {
		fx.ch.Write("telegram:1", "dm1", "hello")
		contexts = append(contexts, fx.sender.nextStream(t).req.Message.ContextID)
	}

	hello()
	hello()
	fx.ch.Write("telegram:1", "dm1", "/new")
	fx.ch.WaitFor(t, "dm1", messengertest.HasText(newConversationReply))
	hello()

	if contexts[0] == "" || contexts[0] != contexts[1] {
		t.Errorf("contexts of follow-up messages = %q, want the same one", contexts[:2])
	}
	if contexts[2] == "" || contexts[2] == contexts[0] {
		t.Errorf("context after /new = %q, want a new one, not %q", contexts[2], contexts[0])
	}
	if got := fx.contextOf(t, "dm1"); got != contexts[2] {
		t.Errorf("ContextOf() = %q, want %q", got, contexts[2])
	}
}

const helpList = "Commands:\n/new - Start a new conversation\n/conversations - List your recent conversations and switch back to one\n/stop - Stop the current task\n/allowed - Show and remove what runs without asking for you\n/voice - Turn voice replies on or off for you\n/help - List the commands"

const startText = "Hi! I'm coder. Write what you need.\n\n" + helpList

func TestChatTurnsReplyWithoutAskingAgent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		identity string
		conv     string
		text     string
		want     string
	}{
		{
			name:     "start greets",
			identity: "telegram:1", conv: "dm1", text: "/start",
			want: startText,
		},
		{
			name:     "start addressed to the bot greets",
			identity: "telegram:1", conv: "dm1", text: "/START@coder_bot",
			want: startText,
		},
		{
			name:     "help lists the commands",
			identity: "telegram:1", conv: "dm1", text: "/help",
			want: helpList,
		},
		{
			name:     "voice without a speech service tells the owner how to set it up",
			identity: "telegram:1", conv: "dm1", text: "/voice on",
			want: "Voice replies aren't set up on this agent. Set up voice with `a2a-serve config set --voice <service>`; see `a2a-serve help config set`.",
		},
		{
			name:     "voice state without a speech service tells the owner how to set it up",
			identity: "telegram:1", conv: "dm1", text: "/voice",
			want: "Voice replies aren't set up on this agent. Set up voice with `a2a-serve config set --voice <service>`; see `a2a-serve help config set`.",
		},
		{
			name:     "voice off",
			identity: "telegram:1", conv: "dm1", text: "/voice off",
			want: "Voice replies are off. /voice on turns them on.",
		},
		{
			name:     "new tells it started a conversation",
			identity: "telegram:1", conv: "dm1", text: "/new",
			want: newConversationReply,
		},
		{
			name:     "conversations without any yet",
			identity: "telegram:1", conv: "dm1", text: "/conversations",
			want: "You have no conversations here yet.",
		},
		{
			name:     "conversations with a number not in the list",
			identity: "telegram:1", conv: "dm1", text: "/conversations 3",
			want: "Send /conversations to see your conversations, then /conversations <number> to switch to one.",
		},
		{
			name:     "unknown sender is told how to link",
			identity: "telegram:9", conv: "dm9", text: "hello",
			want: "I don't know you yet. Ask my owner for a code (`a2a-serve pair invite <you>`), then send: join <code>",
		},
		{
			name:     "wrong code is refused",
			identity: "telegram:9", conv: "dm9", text: "join AAAA-BBBB",
			want: "That code is invalid or has expired. Ask the owner for a new one.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newTurnsFixture(t)

			fx.ch.Write(tc.identity, tc.conv, tc.text)

			_, got := fx.ch.WaitFor(t, tc.conv, messengertest.HasText(tc.want))
			if got.Text != tc.want {
				t.Fatalf("reply = %q, want %q", got.Text, tc.want)
			}
			fx.sender.wantIdle(t)
		})
	}
}

func TestChatTurnsLinkCodeLinksSender(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	code, _, err := auth.MintCode(fx.ctx, fx.store, auth.LocalPairing)
	if err != nil {
		t.Fatalf("MintCode() error = %v", err)
	}

	fx.ch.Write("telegram:9", "dm9", "join "+code)
	fx.ch.WaitFor(t, "dm9", messengertest.HasText("Linked as owner. Write to talk to coder."))
	if diff := cmp.Diff([]messenger.ConvKey{"dm9"}, fx.ch.Links()); diff != "" {
		t.Fatalf("Links() before the reply wrong result (-want +got) diff = %s", diff)
	}
	fx.ch.Write("telegram:9", "dm9", "hello")

	call := fx.sender.nextStream(t)
	if got := sentMessageOf(call.req.Message).Text; got != "hello" {
		t.Fatalf("SendStreamingMessage() text = %q, want %q", got, "hello")
	}
	if !call.caller.IsOwner() {
		t.Fatalf("SendStreamingMessage() caller = %+v, want an owner", call.caller)
	}
}

func TestChatTurnsLinkCodeLimitsFailures(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	for range 15 {
		fx.ch.Write("telegram:9", "dm9", "join WRNG-C0DE")
	}
	fx.ch.WaitFor(t, "dm9", messengertest.HasText("Too many invalid codes."))
}

func TestChatTurnsStop(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		text       string
		hasContext bool
		state      a2a.TaskState
		cancelErr  error
		wantReply  string
		wantCancel bool
	}{
		{name: "no conversation yet", text: "/stop", wantReply: "Nothing is running."},
		{name: "no task in the conversation", text: "/stop", hasContext: true, wantReply: "Nothing is running."},
		{name: "latest task finished", text: "/stop", hasContext: true, state: a2a.TaskStateCompleted, wantReply: "Nothing is running."},
		{name: "latest task running", text: "/stop", hasContext: true, state: a2a.TaskStateWorking, wantReply: "Stopped.", wantCancel: true},
		{name: "latest task waits for input", text: "/stop", hasContext: true, state: a2a.TaskStateInputRequired, wantReply: "Stopped.", wantCancel: true},
		{name: "command addressed to the bot", text: "/stop@coder_bot", hasContext: true, state: a2a.TaskStateWorking, wantReply: "Stopped.", wantCancel: true},
		{name: "task can't be canceled", text: "/stop", hasContext: true, state: a2a.TaskStateWorking, cancelErr: errors.New("boom"), wantReply: "Couldn't stop the task: boom", wantCancel: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newTurnsFixture(t)
			fx.sender.cancelErr = tc.cancelErr
			if tc.hasContext {
				fx.setContext(t, "dm1", "c1")
			}
			if tc.state != "" {
				fx.putTask(t, "t1", "c1", tc.state)
			}

			fx.ch.Write("telegram:1", "dm1", tc.text)

			fx.ch.WaitFor(t, "dm1", func(m messenger.Outbound) bool { return m.Text == tc.wantReply })
			if tc.wantCancel {
				if got := fx.sender.nextCancel(t).ID; got != "t1" {
					t.Fatalf("CancelTask() task = %q, want %q", got, "t1")
				}
			}
			fx.sender.wantIdle(t)
		})
	}
}

func TestChatTurnsStopDoesNotWaitForRunningTurn(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.hold = make(chan struct{})
	fx.setContext(t, "dm1", "c1")
	fx.putTask(t, "t1", "c1", a2a.TaskStateWorking)
	fx.ch.Write("telegram:1", "dm1", "slow")
	fx.sender.nextStream(t)

	fx.ch.Write("telegram:1", "dm1", "/stop")

	fx.ch.WaitFor(t, "dm1", messengertest.HasText("Stopped."))
	if got := fx.sender.nextCancel(t).ID; got != "t1" {
		t.Fatalf("CancelTask() task = %q, want %q", got, "t1")
	}
	close(fx.sender.hold)
	fx.ch.WaitFor(t, "dm1", messengertest.HasText(agentReply))
}

func TestChatTurnsWaitForRunningTurn(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.hold = make(chan struct{})
	fx.ch.Write("telegram:1", "dm1", "slow")
	fx.sender.nextStream(t)

	shortCtx, stopShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stopShort()
	if err := fx.turns.Wait(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ChatTurns.Wait() with a turn running error = %v, want %v", err, context.DeadlineExceeded)
	}

	fx.cancel()
	waitCtx, stopWait := context.WithTimeout(context.Background(), waitTimeout)
	defer stopWait()
	if err := fx.turns.Wait(waitCtx); err != nil {
		t.Fatalf("ChatTurns.Wait() after the stop error = %v, want nil", err)
	}
}

func TestChatTurnsInjectTurnWithoutConversationPostsUnattendedMessage(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)

	if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c-schedule", User: auth.Owner(), Text: "run it"}); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}

	call := fx.sender.nextSend(t)
	want := sentMessage{ContextID: "c-schedule", Text: "run it"}
	if diff := cmp.Diff(want, sentMessageOf(call.req.Message), cmpopts.IgnoreFields(sentMessage{}, "ID")); diff != "" {
		t.Fatalf("SendMessage() message wrong result (-want +got) diff = %s", diff)
	}
	if call.req.Config == nil || !call.req.Config.ReturnImmediately {
		t.Errorf("SendMessage() config = %+v, want ReturnImmediately", call.req.Config)
	}
	if !call.caller.IsOwner() || !call.inProcess {
		t.Errorf("SendMessage() caller = %+v, in process = %v, want the owner in process", call.caller, call.inProcess)
	}
	if !fx.unattended.Has("c-schedule") {
		t.Error("unattended.Has(c-schedule) = false, want true")
	}
	fx.sender.wantIdle(t)
}

func TestChatTurnsInjectTurnRefusedForgetsTheUnattendedContext(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.sendErr = errors.New("anna has 8 unfinished tasks")
	accepted := make(chan error, 1)

	if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c-schedule", User: auth.Owner(), Text: "run it", Accepted: func(err error) { accepted <- err }}); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}

	if err := <-accepted; err == nil {
		t.Fatalf("PostedTurn.Accepted() error = nil, want the refusal")
	}
	if fx.unattended.Has("c-schedule") {
		t.Fatal("unattended.Has(c-schedule) after a refused turn = true, want false")
	}
}

func TestChatTurnsWaitForPostedTurn(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.sends = make(chan senderCall)
	if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c-schedule", User: auth.Owner(), Text: "run it"}); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}

	fx.cancel()
	shortCtx, stopShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stopShort()
	if err := fx.turns.Wait(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ChatTurns.Wait() with a posted turn running error = %v, want %v", err, context.DeadlineExceeded)
	}
	if err := fx.turns.InjectTurn(context.Background(), PostedTurn{ContextID: "c2", User: auth.Owner(), Text: "late"}); err == nil {
		t.Fatalf("turns.InjectTurn() after the stop error = nil, want an error")
	}

	fx.sender.nextSend(t)
	waitCtx, stopWait := context.WithTimeout(context.Background(), waitTimeout)
	defer stopWait()
	if err := fx.turns.Wait(waitCtx); err != nil {
		t.Fatalf("ChatTurns.Wait() once the posted turn ended error = %v, want nil", err)
	}
}

func TestChatTurnsInjectTurnMarksGroupChat(t *testing.T) {
	t.Parallel()
	for name, groupChat := range map[string]bool{"direct chat": false, "group chat": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := newTurnsFixture(t)

			if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c1", User: auth.Owner(), Text: "run it", GroupChat: groupChat}); err != nil {
				t.Fatalf("turns.InjectTurn() error = %v", err)
			}

			if got := fx.sender.nextSend(t).groupChat; got != groupChat {
				t.Fatalf("SendMessage() in a group chat = %v, want %v", got, groupChat)
			}
		})
	}
}

func TestChatTurnsInjectTurnAttachesFiles(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	file := messenger.File{Name: "result.txt", MediaType: "text/plain", Data: []byte("the full result")}

	if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c1", User: auth.Owner(), Text: "the result", Files: []messenger.File{file}}); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}

	call := fx.sender.nextSend(t)
	var got []messenger.File
	for _, p := range call.req.Message.Parts {
		if raw := p.Raw(); raw != nil {
			got = append(got, messenger.File{Name: p.Filename, MediaType: p.MediaType, Data: raw})
		}
	}
	if diff := cmp.Diff([]messenger.File{file}, got); diff != "" {
		t.Fatalf("SendMessage() files wrong result (-want +got) diff = %s", diff)
	}
	if text := a2atext.Parts(call.req.Message.Parts); text != "the result" {
		t.Fatalf("SendMessage() text = %q, want %q", text, "the result")
	}
}

func TestChatTurnsInjectTurnInConversationShowsReplyInChat(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.setContext(t, "dm1", "c1")

	if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c1", User: auth.Owner(), Text: "run it"}); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}

	call := fx.sender.nextStream(t)
	want := sentMessage{ContextID: "c1", Text: "run it"}
	if diff := cmp.Diff(want, sentMessageOf(call.req.Message), cmpopts.IgnoreFields(sentMessage{}, "ID")); diff != "" {
		t.Fatalf("SendStreamingMessage() message wrong result (-want +got) diff = %s", diff)
	}
	fx.ch.WaitFor(t, "dm1", messengertest.HasText(agentReply))
	if fx.unattended.Has("c1") {
		t.Error("unattended.Has(c1) = true, want false for a conversation in a chat")
	}
}

func TestChatTurnsInjectTurnQuietShowsNoRefusal(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.setContext(t, "dm1", "c1")
	fx.sender.streamErr = errors.New("anna has 8 unfinished tasks")
	refused := make(chan error, 2)

	for _, quiet := range []bool{true, false} {
		if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c1", User: auth.Owner(), Text: "run it", Quiet: quiet, Accepted: func(err error) { refused <- err }}); err != nil {
			t.Fatalf("turns.InjectTurn() error = %v", err)
		}
	}

	fx.ch.WaitFor(t, "dm1", func(m messenger.Outbound) bool { return m.Text == "⚠ anna has 8 unfinished tasks" })
	for range 2 {
		if err := <-refused; err == nil {
			t.Fatalf("PostedTurn.Accepted() error = nil, want the refusal")
		}
	}
	if n := strings.Count(fx.ch.Dump(), "⚠"); n != 1 {
		t.Fatalf("refusals shown in the chat = %d, want 1 for the turn that isn't quiet:\n%s", n, fx.ch.Dump())
	}
}

func TestChatTurnsInjectTurnWaitsForPendingQuestion(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.setContext(t, "dm1", "c1")
	fx.putTask(t, "t1", "c1", a2a.TaskStateInputRequired)

	if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c1", User: auth.Owner(), Text: "run it"}); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}
	fx.sender.wantIdle(t)
	fx.endExecution(t, "t1", "c1", a2a.TaskStateCompleted)

	call := fx.sender.nextStream(t)
	if got := sentMessageOf(call.req.Message).Text; got != "run it" {
		t.Fatalf("SendStreamingMessage() text = %q, want %q", got, "run it")
	}
}

func TestChatTurnsInjectTurnWaitsForExecutionToEnd(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.setContext(t, "dm1", "c1")
	fx.putTask(t, "t1", "c1", a2a.TaskStateInputRequired)
	if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c1", User: auth.Owner(), Text: "run it"}); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}

	fx.endExecution(t, "t1", "c1", a2a.TaskStateInputRequired)
	fx.sender.wantIdle(t)
	fx.setTaskState(t, "t1", "c1", a2a.TaskStateWorking)
	fx.sender.wantIdle(t)
	fx.endExecution(t, "t1", "c1", a2a.TaskStateCompleted)

	fx.sender.nextStream(t)
}

func TestChatTurnsInjectTurnWaitsForExecutionThatResumedBeforeTheTurnWoke(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.setContext(t, "dm1", "c1")
	fx.putTask(t, "t1", "c1", a2a.TaskStateInputRequired)
	if err := fx.turns.InjectTurn(fx.ctx, PostedTurn{ContextID: "c1", User: auth.Owner(), Text: "run it"}); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}

	// Holding the conversation keeps the turn from checking the task until
	// the next execution started.
	unlock := fx.queue.lock("fake", "dm1")
	fx.endExecution(t, "t1", "c1", a2a.TaskStateInputRequired)
	fx.setTaskState(t, "t1", "c1", a2a.TaskStateWorking)
	unlock()
	fx.sender.wantIdle(t)
	fx.endExecution(t, "t1", "c1", a2a.TaskStateCompleted)

	fx.sender.nextStream(t)
}

func TestChatTurnsInjectTurnMergesRunsOfAScheduleWhileHeld(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.setContext(t, "dm1", "c1")
	fx.putTask(t, "t1", "c1", a2a.TaskStateInputRequired)
	for _, turn := range []PostedTurn{
		{Text: "run", Key: "schedule:brief"},
		{Text: "result a"},
		{Text: "run", Key: "schedule:brief"},
		{Text: "result b"},
		{Text: "run", Key: "schedule:brief"},
	} {
		turn.ContextID, turn.User = "c1", auth.Owner()
		if err := fx.turns.InjectTurn(fx.ctx, turn); err != nil {
			t.Fatalf("turns.InjectTurn() error = %v", err)
		}
	}
	fx.sender.wantIdle(t)

	fx.endExecution(t, "t1", "c1", a2a.TaskStateCompleted)

	var got []string
	for range 3 {
		got = append(got, sentMessageOf(fx.sender.nextStream(t).req.Message).Text)
	}
	want := []string{
		"run\n\n(Runs skipped while this one waited for an answer in this conversation: 2.)",
		"result a",
		"result b",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("SendStreamingMessage() texts wrong result (-want +got) diff = %s", diff)
	}
	fx.sender.wantIdle(t)
}

func TestChatTurnsInjectTurnWithoutConversationWaitsForPendingQuestion(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.putTask(t, "t1", "c-schedule", a2a.TaskStateInputRequired)
	accepted := make(chan error, 1)
	turn := PostedTurn{ContextID: "c-schedule", User: auth.Owner(), Text: "run it", Accepted: func(err error) { accepted <- err }}
	if err := fx.turns.InjectTurn(fx.ctx, turn); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}
	fx.sender.wantIdle(t)

	fx.endExecution(t, "t1", "c-schedule", a2a.TaskStateCompleted)

	if got := sentMessageOf(fx.sender.nextSend(t).req.Message).Text; got != "run it" {
		t.Fatalf("SendMessage() text = %q, want %q", got, "run it")
	}
	if err := <-accepted; err != nil {
		t.Fatalf("PostedTurn.Accepted() error = %v, want nil", err)
	}
}

func TestChatTurnsDropPostedRemovesWaitingTurns(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.setContext(t, "dm1", "c1")
	fx.putTask(t, "t1", "c1", a2a.TaskStateInputRequired)
	accepted := make(chan error, 1)
	turn := PostedTurn{ContextID: "c1", User: auth.Owner(), Text: "run", Key: "schedule:brief", Accepted: func(err error) { accepted <- err }}
	if err := fx.turns.InjectTurn(fx.ctx, turn); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}

	fx.turns.DropPosted("schedule:brief")

	if err := <-accepted; !errors.Is(err, ErrTurnDropped) {
		t.Fatalf("PostedTurn.Accepted() error = %v, want %v", err, ErrTurnDropped)
	}
	fx.endExecution(t, "t1", "c1", a2a.TaskStateCompleted)
	fx.sender.wantIdle(t)
}

func TestChatTurnsDropPostedOfRemovesWaitingTurnsOfPrincipals(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.setContext(t, "dm1", "c1")
	fx.putTask(t, "t1", "c1", a2a.TaskStateInputRequired)
	accepted := make(chan error, 1)
	user := auth.Principal{ID: "pair:bob"}
	turn := PostedTurn{ContextID: "c1", User: user, Text: "run", Accepted: func(err error) { accepted <- err }}
	if err := fx.turns.InjectTurn(fx.ctx, turn); err != nil {
		t.Fatalf("turns.InjectTurn() error = %v", err)
	}

	fx.turns.posted.DropUsers([]string{"pair:bob"})

	if err := <-accepted; !errors.Is(err, ErrTurnDropped) {
		t.Fatalf("PostedTurn.Accepted() error = %v, want %v", err, ErrTurnDropped)
	}
	fx.endExecution(t, "t1", "c1", a2a.TaskStateCompleted)
	fx.sender.wantIdle(t)
}

func TestChatTurnsTypedAnswer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		text       string
		wantOption string
		wantLabel  string
	}{
		{text: "approve", wantOption: "once", wantLabel: "Allow"},
		{text: "yes", wantOption: "once", wantLabel: "Allow"},
		{text: "Always.", wantOption: "always", wantLabel: "Always allow"},
		{text: "deny", wantOption: "reject", wantLabel: "Deny"},
	}
	for _, tc := range tests {
		t.Run(tc.text, func(t *testing.T) {
			t.Parallel()
			fx := newTurnsFixture(t)
			rec := fx.askPendingQuestion(t, "dm1", a2a.TaskStateInputRequired)

			fx.ch.Write("telegram:1", "dm1", tc.text)

			call := fx.sender.nextStream(t)
			wantMsg, err := question.AnswerMessage("t1", "c1", &question.Question{ID: "tool1"}, tc.wantOption, tc.wantLabel+" by telegram:1")
			if err != nil {
				t.Fatalf("AnswerMessage() error = %v", err)
			}
			if got := call.req.Message; got.TaskID != "t1" || got.ContextID != "c1" || partsJSON(t, got) != partsJSON(t, wantMsg) {
				t.Fatalf("SendStreamingMessage() message = %+v, want the answer %q to task t1 in context c1", got, tc.wantOption)
			}
			got := fx.question(t, rec.ID)
			if got.AnsweredBy != auth.OwnerID || got.Answer != tc.wantOption {
				t.Errorf("question answered by %q with %q, want %q with %q", got.AnsweredBy, got.Answer, auth.OwnerID, tc.wantOption)
			}
			fx.wantNoPendingQuestion(t, "dm1")
			fx.ch.WaitFor(t, "dm1", messengertest.HasText("✓ "+tc.wantLabel+" by telegram:1"))
		})
	}
}

func TestChatTurnsTypedAnswerWithSeveralOpenQuestions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		replyTo   int
		wantTask  a2a.TaskID
		wantReply string
	}{
		{name: "reply to the first question", replyTo: 1, wantTask: "t1"},
		{name: "reply to the second question", replyTo: 2, wantTask: "t2"},
		{name: "no reply", wantReply: "Several questions wait for an answer here. Reply to the message of the question you answer."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newTurnsFixture(t)
			first, firstRef := fx.askInDM1(t, "t1", "c1")
			second, secondRef := fx.askInDM1(t, "t2", "c2")
			in := fx.ch.Message("telegram:1", "dm1", "approve")
			switch tc.replyTo {
			case 1:
				in.ReplyTo = messenger.Ref{Conv: "dm1", ID: firstRef}
			case 2:
				in.ReplyTo = messenger.Ref{Conv: "dm1", ID: secondRef}
			}

			fx.ch.Deliver(in)

			if tc.wantReply != "" {
				fx.ch.WaitFor(t, "dm1", messengertest.HasText(tc.wantReply))
				fx.sender.wantIdle(t)
			} else if got := fx.sender.nextSend(t).req.Message.TaskID; got != tc.wantTask {
				t.Fatalf("SendMessage() task = %q, want %q", got, tc.wantTask)
			}
			answered := map[a2a.TaskID]string{}
			for _, rec := range []store.Question{first, second} {
				if by := fx.question(t, rec.ID).AnsweredBy; by != "" {
					answered[a2a.TaskID(rec.TaskID)] = by
				}
			}
			want := map[a2a.TaskID]string{}
			if tc.wantTask != "" {
				want[tc.wantTask] = auth.OwnerID
			}
			if diff := cmp.Diff(want, answered); diff != "" {
				t.Fatalf("answered questions wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestChatTurnsTypedAnswerAfterButtonAnswersTheOtherQuestion(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	first, firstRef := fx.askInDM1(t, "t1", "c1")
	second, _ := fx.askInDM1(t, "t2", "c2")

	fx.ch.Click("telegram:1", "dm1", firstRef, &messenger.Question{ID: first.ID}, 0)
	if got := fx.sender.nextSend(t).req.Message.TaskID; got != "t1" {
		t.Fatalf("SendMessage() task = %q, want t1", got)
	}
	fx.ch.Write("telegram:1", "dm1", "deny")

	if got := fx.sender.nextSend(t).req.Message.TaskID; got != "t2" {
		t.Fatalf("SendMessage() task = %q, want t2", got)
	}
	if got := fx.question(t, second.ID).Answer; got != "reject" {
		t.Fatalf("question answer = %q, want %q", got, "reject")
	}
}

func TestChatTurnsOtherTextKeepsApprovalPending(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	rec := fx.askPendingQuestion(t, "dm1", a2a.TaskStateInputRequired)

	fx.ch.Write("telegram:1", "dm1", "what would it push?")

	fx.ch.WaitFor(t, "dm1", messengertest.HasText("A tool call waits for your approval, so I didn't send this to the agent. Answer it with one of: approve, always, deny, or send /stop to stop the task."))
	fx.sender.wantIdle(t)
	if by := fx.question(t, rec.ID).AnsweredBy; by != "" {
		t.Fatalf("question answered by %q, want nobody", by)
	}
}

func TestChatTurnsTypedAnswerToClosedQuestionIsAMessage(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	rec := fx.askPendingQuestion(t, "dm1", a2a.TaskStateCompleted)

	fx.ch.Write("telegram:1", "dm1", "deny")

	call := fx.sender.nextStream(t)
	want := sentMessage{ContextID: "c1", Text: "deny"}
	if diff := cmp.Diff(want, sentMessageOf(call.req.Message), cmpopts.IgnoreFields(sentMessage{}, "ID", "Metadata")); diff != "" {
		t.Fatalf("SendStreamingMessage() message wrong result (-want +got) diff = %s", diff)
	}
	fx.wantNoPendingQuestion(t, "dm1")
	fx.ch.WaitFor(t, "dm1", messengertest.HasText("✗ The task no longer waits for an answer."))
	if by := fx.question(t, rec.ID).AnsweredBy; by != "" {
		t.Fatalf("question answered by %q, want nobody", by)
	}
}

func TestChatTurnsMemberCantAnswerPermissionOfOthers(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.link(t, linkSpec{pairing: "anna", role: auth.RoleMember, messenger: "fake", identity: "telegram:2", conv: "dm2"})
	rec := fx.askPendingQuestion(t, "dm2", a2a.TaskStateInputRequired)

	fx.ch.Write("telegram:2", "dm2", "approve")

	fx.ch.WaitFor(t, "dm2", messengertest.HasText("Only the person who started the task or an owner can answer this."))
	if by := fx.question(t, rec.ID).AnsweredBy; by != "" {
		t.Fatalf("question answered by %q, want nobody", by)
	}
	fx.sender.wantIdle(t)
}

func TestChatTurnsButtonAnswersQuestionOnce(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	rec := fx.askPendingQuestion(t, "dm1", a2a.TaskStateInputRequired)
	ref, q := fx.ch.WaitFor(t, "dm1", messengertest.HasQuestion)

	fx.ch.Click("telegram:1", "dm1", ref, q.Question, 2)

	call := fx.sender.nextStream(t)
	wantMsg, err := question.AnswerMessage("t1", "c1", &question.Question{ID: "tool1"}, "reject", "Deny by owner")
	if err != nil {
		t.Fatalf("AnswerMessage() error = %v", err)
	}
	if partsJSON(t, call.req.Message) != partsJSON(t, wantMsg) {
		t.Fatalf("SendStreamingMessage() message = %+v, want the answer reject", call.req.Message)
	}
	if got := fx.question(t, rec.ID).Answer; got != "reject" {
		t.Errorf("question answer = %q, want %q", got, "reject")
	}

	fx.ch.Click("telegram:1", "dm1", ref, q.Question, 0)

	fx.ch.WaitFor(t, "dm1", messengertest.HasText("Already answered."))
	fx.sender.wantIdle(t)
}

func TestChatTurnsDropsRedeliveredMessages(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	first := fx.ch.Message("telegram:1", "dm1", "hello")
	second := fx.ch.Message("telegram:1", "dm1", "again")

	fx.sender.hold = make(chan struct{})

	fx.ch.Deliver(first)
	ids := []string{fx.sender.nextStream(t).req.Message.ID}
	fx.ch.Deliver(first)
	fx.ch.Deliver(second)
	waitFor(t, "the second message to wait", func() bool { return waitingMessages(fx.queue, "fake", "dm1") == 1 })
	close(fx.sender.hold)

	ids = append(ids, fx.sender.nextStream(t).req.Message.ID)
	want := []string{"fake:" + first.MessageID, "fake:" + second.MessageID}
	if diff := cmp.Diff(want, ids); diff != "" {
		t.Fatalf("SendStreamingMessage() message IDs wrong result (-want +got) diff = %s", diff)
	}
	fx.sender.wantIdle(t)
}

func TestChatTurnsHandlesConversationInArrivalOrder(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	gate := make(chan struct{})
	slow := fx.ch.Message("telegram:1", "dm1", "first")
	slow.Prepare = func(context.Context, *messenger.Inbound) error {
		<-gate
		return nil
	}

	fx.ch.Deliver(slow)
	fx.ch.Write("telegram:1", "dm1", "second")
	waitFor(t, "the second message to wait", func() bool { return waitingMessages(fx.queue, "fake", "dm1") == 1 })
	fx.sender.wantIdle(t)
	close(gate)

	if got := sentMessageOf(fx.sender.nextStream(t).req.Message).Text; got != "first\nsecond" {
		t.Fatalf("SendStreamingMessage() text = %q, want %q", got, "first\nsecond")
	}
	fx.sender.wantIdle(t)
}

func TestChatTurnsShowsTheEndOfATurnTheServerStopped(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.hold = make(chan struct{})
	fx.ch.Write("telegram:1", "dm1", "slow")
	fx.sender.nextStream(t)

	fx.cancel()

	fx.ch.WaitFor(t, "dm1", messengertest.HasText(serverStoppedText))
}

func TestChatTurnsShowsTheEndOfATurnThatEndedLongAfterTheStop(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.hold = make(chan struct{})
	fx.sender.turnEnd = make(chan struct{})
	fx.ch.Write("telegram:1", "dm1", "slow")
	fx.sender.nextStream(t)

	fx.cancel()
	time.Sleep(2 * testTimings.StopGrace)
	close(fx.sender.turnEnd)

	fx.ch.WaitFor(t, "dm1", messengertest.HasText(serverStoppedText))
}

func TestChatTurnsShowsTheEndOfATurnThatEndedLongAfterItsLastOutput(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.hold = make(chan struct{})
	fx.sender.turnEnd = make(chan struct{})
	fx.sender.stoppedOutput = []a2a.Event{&a2a.TaskArtifactUpdateEvent{TaskID: "stopped", Artifact: &a2a.Artifact{ID: "a", Parts: a2a.ContentParts{a2a.NewTextPart("Working")}}}}
	fx.ch.Write("telegram:1", "dm1", "slow")
	fx.sender.nextStream(t)

	fx.cancel()
	fx.ch.WaitFor(t, "dm1", messengertest.HasText("Working"))
	time.Sleep(2 * testTimings.StopGrace)
	close(fx.sender.turnEnd)

	fx.ch.WaitFor(t, "dm1", messengertest.HasText(serverStoppedText))
}

func TestChatTurnsTellsAWaitingMessageThatTheServerStopped(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.hold = make(chan struct{})
	fx.ch.Write("telegram:1", "dm1", "slow")
	fx.sender.nextStream(t)
	waiting := fx.ch.Message("telegram:1", "dm1", "and then?")
	fx.ch.Deliver(waiting)
	waitFor(t, "the message to wait", func() bool { return waitingMessages(fx.queue, "fake", "dm1") == 1 })

	fx.cancel()

	_, got := fx.ch.WaitFor(t, "dm1", messengertest.HasText("The server restarted before your message reached the agent. Send it again."))
	if got.ReplyTo.ID != waiting.MessageID {
		t.Fatalf("Send() reply to = %q, want the waiting message %q", got.ReplyTo.ID, waiting.MessageID)
	}
	fx.sender.wantIdle(t)
}

func TestChatTurnsMessagesThatMovedToNewThreadsDontWaitForEachOther(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.hold = make(chan struct{})
	toThread := func(text, thread string) messenger.Inbound {
		in := fx.ch.Message("telegram:1", "channel", text)
		in.Prepare = func(_ context.Context, in *messenger.Inbound) error {
			in.Conv = messenger.ConvKey(thread)
			return nil
		}
		return in
	}

	fx.ch.Deliver(toThread("alice", "thread1"))
	if got := sentMessageOf(fx.sender.nextStream(t).req.Message).Text; got != "alice" {
		t.Fatalf("SendStreamingMessage() text = %q, want %q", got, "alice")
	}
	fx.ch.Deliver(toThread("bob", "thread2"))

	if got := sentMessageOf(fx.sender.nextStream(t).req.Message).Text; got != "bob" {
		t.Fatalf("SendStreamingMessage() text = %q, want %q", got, "bob")
	}
	fx.ch.Write("telegram:1", "thread1", "alice again")
	waitFor(t, "the reply in the thread to wait", func() bool { return waitingMessages(fx.queue, "fake", "thread1") == 1 })
	fx.sender.wantIdle(t)
	if fx.queue.busy("fake", "channel") {
		t.Fatal("ConversationQueue.busy(channel) = true, want the messages out of the channel's line")
	}
	close(fx.sender.hold)
	if got := sentMessageOf(fx.sender.nextStream(t).req.Message).Text; got != "alice again" {
		t.Fatalf("SendStreamingMessage() text = %q, want %q", got, "alice again")
	}
}

func TestChatTurnsSendsMessagesThatWaitedForATurnTogether(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.hold = make(chan struct{})
	fx.ch.Write("telegram:1", "dm1", "first")
	fx.sender.nextStream(t)
	second := fx.ch.Message("telegram:1", "dm1", "second")
	second.Name = "Anna"
	third := fx.ch.Message("telegram:1", "dm1", "third")
	third.Name = "Anna"

	fx.ch.Deliver(second)
	fx.ch.Deliver(third)
	waitFor(t, "the messages to wait", func() bool { return waitingMessages(fx.queue, "fake", "dm1") == 2 })
	close(fx.sender.hold)

	call := fx.sender.nextStream(t)
	want := sentMessage{
		ID:        "fake:" + second.MessageID,
		ContextID: fx.contextOf(t, "dm1"),
		Text:      "second\nthird",
		Metadata:  map[string]any{"messenger": "fake", "identity": "telegram:1", "sender": "Anna"},
	}
	if diff := cmp.Diff(want, sentMessageOf(call.req.Message)); diff != "" {
		t.Fatalf("SendStreamingMessage() message wrong result (-want +got) diff = %s", diff)
	}
	fx.sender.wantIdle(t)
}

func TestChatTurnsLimitsConcurrentDownloads(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	gate := make(chan struct{})
	var mu sync.Mutex
	running, most := 0, 0
	for i := range maxDownloads + 2 {
		in := fx.ch.Message("telegram:1", "dm"+strconv.Itoa(i), "look")
		in.Prepare = func(context.Context, *messenger.Inbound) error {
			mu.Lock()
			running++
			most = max(most, running)
			mu.Unlock()
			<-gate
			mu.Lock()
			running--
			mu.Unlock()
			return nil
		}
		fx.ch.Deliver(in)
	}
	current := func() int {
		mu.Lock()
		defer mu.Unlock()
		return running
	}
	waitFor(t, "the downloads to start", func() bool { return current() == maxDownloads })
	time.Sleep(50 * time.Millisecond)

	close(gate)

	for range maxDownloads + 2 {
		fx.sender.nextStream(t)
	}
	mu.Lock()
	defer mu.Unlock()
	if most != maxDownloads {
		t.Fatalf("downloads at once = %d, want %d", most, maxDownloads)
	}
}

func TestChatTurnsChecksGuestBudgetBeforeDownloading(t *testing.T) {
	t.Parallel()
	used := errors.New("this agent took all the guest tasks it takes in an hour")
	fx := newTurnsFixtureWith(t, auth.Policy{Guests: []string{auth.MemberAnyone}}, fakeBudget{err: used})
	in := fx.ch.Message("telegram:9", "dm9", "look")
	prepared := make(chan struct{}, 1)
	in.Prepare = func(context.Context, *messenger.Inbound) error {
		prepared <- struct{}{}
		return nil
	}

	fx.ch.Deliver(in)

	fx.ch.WaitFor(t, "dm9", messengertest.HasText(used.Error()))
	select {
	case <-prepared:
		t.Fatal("Inbound.Prepare() called, want the message refused before downloading")
	default:
	}
	fx.sender.wantIdle(t)
}

func TestChatTurnsTellsMessengerWhoWasAdmitted(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.ch.Write("telegram:9", "dm9", "from a stranger")
	fx.ch.WaitFor(t, "dm9", messengertest.HasText("I don't know you yet"))

	fx.ch.Write("telegram:1", "dm1", "from the owner")
	fx.sender.nextStream(t)

	if diff := cmp.Diff([]string{"from the owner"}, fx.ch.AdmittedTexts()); diff != "" {
		t.Fatalf("Admitted() messages wrong result (-want +got) diff = %s", diff)
	}
}

func TestChatTurnsSplitsGuestBatches(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixtureWith(t, auth.Policy{Guests: []string{auth.MemberAnyone}}, fakeBudget{})
	fx.sender.hold = make(chan struct{})
	fx.ch.Write("telegram:9", "dm9", "first")
	fx.sender.nextStream(t)
	for i := range maxGuestBatch + 1 {
		fx.ch.Write("telegram:9", "dm9", "m"+strconv.Itoa(i))
	}
	waitFor(t, "the messages to wait", func() bool { return waitingMessages(fx.queue, "fake", "dm9") == maxGuestBatch+1 })

	close(fx.sender.hold)

	var got []int
	for range 2 {
		got = append(got, len(fx.sender.nextStream(t).req.Message.Parts))
	}
	if diff := cmp.Diff([]int{maxGuestBatch, 1}, got); diff != "" {
		t.Fatalf("SendStreamingMessage() parts per turn wrong result (-want +got) diff = %s", diff)
	}
}

// withFiles returns a message whose Prepare adds a file of size bytes.
func withFiles(in messenger.Inbound, size int) messenger.Inbound {
	in.Prepare = func(_ context.Context, in *messenger.Inbound) error {
		in.Files = []messenger.File{{Name: "a.bin", Data: make([]byte, size)}}
		return nil
	}
	return in
}

func TestChatTurnsLimitsGuestFiles(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// held are the sizes of the files of messages whose turns run, by
		// sender.
		held      map[string]int
		text      string
		size      int
		wantParts int
	}{
		{name: "files of a guest within the budget", text: "look", size: testGuestFiles / 4, wantParts: 2},
		{name: "files of a guest over their part", text: "look", size: testGuestFiles/2 + 1, wantParts: 1},
		{name: "files of a guest whose earlier files wait", held: map[string]int{"telegram:9": testGuestFiles / 2}, text: "look", size: 1, wantParts: 1},
		{name: "files of a guest while others hold the budget", held: map[string]int{"telegram:7": testGuestFiles / 2, "telegram:8": testGuestFiles / 2}, text: "look", size: 1, wantParts: 1},
		{name: "only files of a guest over their part", size: testGuestFiles/2 + 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newTurnsFixtureWith(t, auth.Policy{Guests: []string{auth.MemberAnyone}}, fakeBudget{})
			fx.sender.hold = make(chan struct{})
			defer close(fx.sender.hold)
			for identity, size := range tc.held {
				fx.ch.Deliver(withFiles(fx.ch.Message(identity, "dm-"+identity, "hold"), size))
				fx.sender.nextStream(t)
			}

			fx.ch.Deliver(withFiles(fx.ch.Message("telegram:9", "dm9", tc.text), tc.size))

			if tc.wantParts == 2 {
				if got := len(fx.sender.nextStream(t).req.Message.Parts); got != 2 {
					t.Fatalf("SendStreamingMessage() parts = %d, want the text and the file", got)
				}
				return
			}
			fx.ch.WaitFor(t, "dm9", messengertest.HasText("⚠ The agent doesn't see a.bin"))
			if tc.wantParts == 0 {
				fx.sender.wantIdle(t)
				return
			}
			if got := len(fx.sender.nextStream(t).req.Message.Parts); got != tc.wantParts {
				t.Fatalf("SendStreamingMessage() parts = %d, want %d", got, tc.wantParts)
			}
		})
	}
}

func TestChatTurnsGivesGuestFilesBackWhenTheTurnEnds(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixtureWith(t, auth.Policy{Guests: []string{auth.MemberAnyone}}, fakeBudget{})
	for i := range 3 {
		fx.ch.Deliver(withFiles(fx.ch.Message("telegram:9", "dm9", "look "+strconv.Itoa(i)), testGuestFiles/2))
		fx.sender.nextStream(t)
		fx.ch.WaitFor(t, "dm9", messengertest.HasText(agentReply))
	}
}

func TestChatTurnsTellsSenderWhenPreparingTheMessageFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		text       string
		prepareErr error
		wantNotice string
		wantTurn   bool
	}{
		{
			name:       "attachment that failed to download",
			text:       "look at this",
			prepareErr: &messenger.AttachmentError{Name: "report.pdf", Err: errors.New("timeout")},
			wantNotice: "⚠ I couldn't download report.pdf, so the agent doesn't see it.",
			wantTurn:   true,
		},
		{
			name: "several attachments that failed to download",
			text: "look at this",
			prepareErr: errors.Join(
				&messenger.AttachmentError{Name: "a.png", Err: errors.New("timeout")},
				errors.New("recording thread"),
				&messenger.AttachmentError{Name: "b.png", Err: errors.New("timeout")},
			),
			wantNotice: "⚠ I couldn't download a.png, b.png, so the agent doesn't see them.",
			wantTurn:   true,
		},
		{
			name:       "message with only a failed attachment",
			prepareErr: &messenger.AttachmentError{Name: "report.pdf", Err: errors.New("timeout")},
			wantNotice: "⚠ I couldn't download report.pdf, so the agent doesn't see it.",
		},
		{
			name:       "attachment over the size limit",
			text:       "look at this",
			prepareErr: &messenger.AttachmentError{Name: "big.zip", Err: &messenger.TooLargeError{Limit: 20 << 20}},
			wantNotice: "⚠ I couldn't download big.zip (over 20 MiB), so the agent doesn't see it.",
			wantTurn:   true,
		},
		{
			name:       "message that can't be handled",
			text:       "hello",
			prepareErr: &messenger.DroppedError{Reason: "⚠ I couldn't start a thread, so I ignored your message.", Err: errors.New("missing access")},
			wantNotice: "⚠ I couldn't start a thread, so I ignored your message.",
		},
		{name: "other error", text: "hello", prepareErr: errors.New("recording thread"), wantTurn: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newTurnsFixture(t)
			in := fx.ch.Message("telegram:1", "dm1", tc.text)
			in.Prepare = func(context.Context, *messenger.Inbound) error { return tc.prepareErr }

			fx.ch.Deliver(in)

			if tc.wantNotice != "" {
				fx.ch.WaitFor(t, "dm1", func(m messenger.Outbound) bool { return m.Text == tc.wantNotice })
			}
			if tc.wantTurn {
				fx.sender.nextStream(t)
				return
			}
			fx.sender.wantIdle(t)
		})
	}
}

func TestChatTurnsShowsStreamError(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.sender.streamErr = errors.New("agent unreachable")

	fx.ch.Write("telegram:1", "dm1", "hello")

	fx.ch.WaitFor(t, "dm1", func(m messenger.Outbound) bool { return m.Text == "⚠ agent unreachable" })
}

func TestChatTurnsAnswerThatFailsToRecordKeepsQuestionPending(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	rec := fx.askPendingQuestion(t, "dm1", a2a.TaskStateInputRequired)
	rec.ID = "missing1"
	if err := fx.store.AddPendingQuestion(fx.ctx, "fake", "dm1", rec.ID); err != nil {
		t.Fatalf("AddPendingQuestion() error = %v", err)
	}
	q := approvals.FromRecord(rec)
	in := messenger.Inbound{Messenger: "fake", Conv: "dm1", Text: "approve"}

	fx.turns.answerIn(fx.ctx, fx.ch, in, auth.Owner(), rec, q, q.Options[0])

	fx.ch.WaitFor(t, "dm1", messengertest.HasText("Couldn't send the answer"))
	if ids, err := fx.store.PendingQuestions(fx.ctx, "fake", "dm1"); err != nil || !slices.Contains(ids, rec.ID) {
		t.Fatalf("PendingQuestions() = %q, %v, want %q among them", ids, err, rec.ID)
	}
}

func TestChatTurnsCommandWithTextGoesToAgent(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.ch.Write("telegram:1", "dm1", "/new idea for the parser")
	call := fx.sender.nextStream(t)
	if got := call.req.Message.Parts[0].Text(); got != "/new idea for the parser" {
		t.Fatalf("SendStreamingMessage() text = %q, want the message as sent", got)
	}
}

func TestChatTurnsVoiceReplies(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.cfg.Store(&agentdir.Config{Name: "coder", Voice: agentdir.VoiceConfig{Service: "http://localhost:8000/v1"}})
	fx.link(t, linkSpec{pairing: "anna", role: auth.RoleMember, messenger: "fake", identity: "telegram:2", conv: "dm2"})
	modes := func(conv, identity string) []string {
		t.Helper()
		fx.ch.Write(identity, conv, "hello")
		call := fx.sender.nextStream(t)
		if call.req.Config == nil {
			return nil
		}
		return call.req.Config.AcceptedOutputModes
	}

	if got := modes("dm2", "telegram:2"); got != nil {
		t.Fatalf("accepted output modes before /voice on = %q, want none", got)
	}
	fx.ch.Write("telegram:2", "dm2", "/voice on")
	fx.ch.WaitFor(t, "dm2", messengertest.HasText("Voice replies are on. I'll send a voice note with each answer. /voice off turns them off."))
	if diff := cmp.Diff([]string{"text/plain", "audio/ogg"}, modes("dm2", "telegram:2")); diff != "" {
		t.Fatalf("accepted output modes after /voice on wrong result (-want +got) diff = %s", diff)
	}
	if got := modes("dm1", "telegram:1"); got != nil {
		t.Fatalf("accepted output modes of another person = %q, want none", got)
	}
	fx.ch.Write("telegram:2", "dm2", "/voice off")
	fx.ch.WaitFor(t, "dm2", messengertest.HasText("Voice replies are off. /voice on turns them on."))
	if got := modes("dm2", "telegram:2"); got != nil {
		t.Fatalf("accepted output modes after /voice off = %q, want none", got)
	}
}

func TestChatTurnsVoiceNotSetUpForMember(t *testing.T) {
	t.Parallel()
	fx := newTurnsFixture(t)
	fx.link(t, linkSpec{pairing: "anna", role: auth.RoleMember, messenger: "fake", identity: "telegram:2", conv: "dm2"})
	fx.ch.Write("telegram:2", "dm2", "/voice on")
	fx.ch.WaitFor(t, "dm2", messengertest.HasText("Voice replies aren't set up on this agent. Ask its owner to set them up."))
	fx.sender.wantIdle(t)
}
