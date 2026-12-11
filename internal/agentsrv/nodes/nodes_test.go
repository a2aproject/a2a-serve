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

package nodes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/a2alimit"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/auth"
	"github.com/a2aproject/a2a-serve/internal/egressrules"
	"github.com/a2aproject/a2a-serve/internal/mailboxapi"
	"github.com/a2aproject/a2a-serve/internal/network"
	"github.com/a2aproject/a2a-serve/internal/store"
	"github.com/a2aproject/a2a-serve/internal/store/storetest"
)

func viewer(ctx context.Context) (string, bool, error) {
	if p, ok := auth.Caller(ctx); ok {
		return p.ID, p.IsOwner(), nil
	}
	return "", true, nil
}

func newHost(t *testing.T) *Host {
	t.Helper()
	st := storetest.Open(t)
	h := New(t.Context(), Config{
		Store:          st,
		Viewer:         viewer,
		Runtime:        agentdir.NewRuntime(agentdir.Dir{}, &agentdir.Config{Name: "assistant"}, nil),
		BaseURL:        func() string { return "https://assistant.example.com" },
		WebhookRetries: []time.Duration{0},
		Advertised:     func(string) bool { return true },
	})
	t.Cleanup(h.Stop)
	return h
}

func openTask(t *testing.T, h *Host, id a2a.TaskID) *nodeWaiter {
	t.Helper()
	w, err := h.openTask(id, "grok", "", false)
	if err != nil {
		t.Fatalf("openTask() error = %v", err)
	}
	return w
}

func postEvent(t *testing.T, h *Host, node string, taskID a2a.TaskID, ev mailboxapi.Event) (int, mailboxapi.EventResult) {
	t.Helper()
	body, err := json.Marshal(ev)
	if err != nil {
		t.Errorf("json.Marshal() error = %v", err)
		return 0, mailboxapi.EventResult{}
	}
	r := httptest.NewRequest(http.MethodPost, "/mailbox/api/tasks/"+string(taskID)+"/events", bytes.NewReader(body))
	r.SetPathValue("id", string(taskID))
	w := httptest.NewRecorder()
	h.handleEvent(w, r, "", store.Node{ID: node})
	var res mailboxapi.EventResult
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Errorf("json.Unmarshal() error = %v", err)
		}
	}
	return w.Code, res
}

func TestSenderOf(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		caller *auth.Principal
		want   mailboxapi.Sender
	}{
		{name: "no caller", want: mailboxapi.Sender{Kind: mailboxapi.SenderServer}},
		{name: "owner", caller: &auth.Principal{ID: "pair:me", Role: auth.RoleOwner}, want: mailboxapi.Sender{Kind: mailboxapi.SenderOwner, Name: "pair:me"}},
		{name: "member", caller: &auth.Principal{ID: "pair:anna", Role: auth.RoleMember}, want: mailboxapi.Sender{Kind: mailboxapi.SenderMember, Name: "pair:anna"}},
		{name: "hosting agent", caller: &auth.Principal{ID: "agent:assistant", Role: auth.RoleMember, OnBehalfOf: "pair:anna"}, want: mailboxapi.Sender{Kind: mailboxapi.SenderAgent, Name: "assistant", OnBehalfOf: "pair:anna"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if tc.caller != nil {
				ctx = auth.WithPrincipal(ctx, *tc.caller)
			}
			if diff := cmp.Diff(tc.want, senderOf(ctx, "assistant")); diff != "" {
				t.Fatalf("senderOf() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestInstructionsKeepTheNodeToken(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{mailboxapi.KindTask, mailboxapi.KindMessage} {
		got := instructions(mailboxapi.Envelope{Kind: kind, TaskID: "t1", ReplyURL: "https://agent.example.com/mailbox/api/tasks/t1/events"})
		if strings.Contains(got, "token") || strings.Contains(got, "replyUrl") {
			t.Fatalf("instructions(%s) = %q, want no mention of the node token or replyUrl", kind, got)
		}
		if !strings.Contains(got, "mailbox reply t1") {
			t.Fatalf("instructions(%s) = %q, want the reply command", kind, got)
		}
		if !strings.Contains(got, "mailbox peers") {
			t.Fatalf("instructions(%s) = %q, want the peers command", kind, got)
		}
	}
}

func TestEventOverMessageLimitsRefused(t *testing.T) {
	t.Parallel()
	manyParts := make([]*a2a.Part, a2alimit.MaxParts)
	for i := range manyParts {
		manyParts[i] = a2a.NewTextPart("p")
	}
	tests := []struct {
		name    string
		ev      mailboxapi.Event
		wantErr string
	}{
		{
			name:    "too many parts",
			ev:      mailboxapi.Event{State: "completed", Text: "done", Parts: manyParts},
			wantErr: fmt.Sprintf("a reply may have at most %d parts, got %d", a2alimit.MaxParts, a2alimit.MaxParts+1),
		},
		{
			name:    "too much text in artifacts",
			ev:      mailboxapi.Event{State: "working", Artifacts: []*a2a.Artifact{{Parts: []*a2a.Part{a2a.NewTextPart(strings.Repeat("a", a2alimit.MaxText))}}, {Parts: []*a2a.Part{a2a.NewTextPart("b")}}}},
			wantErr: fmt.Sprintf("the text and data of a reply may have at most %d bytes, got %d", a2alimit.MaxText, a2alimit.MaxText+1),
		},
		{
			name:    "too much data in artifacts",
			ev:      mailboxapi.Event{State: "working", Artifacts: []*a2a.Artifact{{Parts: []*a2a.Part{a2a.NewDataPart(strings.Repeat("a", a2alimit.MaxText))}}}},
			wantErr: fmt.Sprintf("the text and data of a reply may have at most %d bytes, got %d", a2alimit.MaxText, a2alimit.MaxText+2),
		},
		{
			name:    "too much metadata",
			ev:      mailboxapi.Event{State: "working", Artifacts: []*a2a.Artifact{{Parts: []*a2a.Part{a2a.NewTextPart("a")}, Metadata: map[string]any{"k": strings.Repeat("m", a2alimit.MaxMetadata)}}}},
			wantErr: fmt.Sprintf("the metadata of a reply and its parts may have at most %d bytes, got %d", a2alimit.MaxMetadata, a2alimit.MaxMetadata+8),
		},
		{
			name:    "null part in an artifact",
			ev:      mailboxapi.Event{State: "working", Artifacts: []*a2a.Artifact{{Parts: []*a2a.Part{a2a.NewTextPart("a"), nil}}}},
			wantErr: "part 2 of a reply is null",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := New(t.Context(), Config{})
			body, err := json.Marshal(tc.ev)
			if err != nil {
				t.Fatalf("json.Marshal() error = %v", err)
			}
			r := httptest.NewRequest(http.MethodPost, "/mailbox/api/tasks/t1/events", bytes.NewReader(body))
			r.SetPathValue("id", "t1")
			w := httptest.NewRecorder()

			h.handleEvent(w, r, "", store.Node{ID: "grok"})

			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.wantErr) {
				t.Fatalf("handleEvent() = %d %s, want %d with %q", w.Code, w.Body, http.StatusBadRequest, tc.wantErr)
			}
		})
	}
}

func TestRepeatedEventInLaterTurn(t *testing.T) {
	t.Parallel()
	h := New(t.Context(), Config{})
	node := store.Node{ID: "grok"}
	ev := mailboxapi.Event{IdempotencyKey: "k1", State: "input-required", Text: "which one?"}

	post := func() mailboxapi.EventResult {
		t.Helper()
		body, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("json.Marshal() error = %v", err)
		}
		r := httptest.NewRequest(http.MethodPost, "/mailbox/api/tasks/t1/events", bytes.NewReader(body))
		r.SetPathValue("id", "t1")
		w := httptest.NewRecorder()
		h.handleEvent(w, r, "", node)
		if w.Code != http.StatusOK {
			t.Fatalf("handleEvent() status = %d, want %d: %s", w.Code, http.StatusOK, w.Body)
		}
		var res mailboxapi.EventResult
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatalf("json.Unmarshal() error = %v", err)
		}
		return res
	}
	turn := func(wantDuplicate bool) {
		t.Helper()
		w := openTask(t, h, "t1")
		defer h.closeTask("t1", w)
		go func() {
			select {
			case d := <-w.events:
				d.result <- nil
			case <-w.done:
			}
		}()
		if got := post(); got.Duplicate {
			t.Fatalf("handleEvent() Duplicate = %v, want false", got.Duplicate)
		}
		if got := post(); got.Duplicate != wantDuplicate {
			t.Fatalf("handleEvent() retried Duplicate = %v, want %v", got.Duplicate, wantDuplicate)
		}
	}
	turn(true)
	turn(true)
}

func TestTasksFailsInterruptedTasksOfCanceledRequest(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	owner := auth.WithPrincipal(t.Context(), auth.Owner())
	task := &a2a.Task{ID: "t1", ContextID: "c1", Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}
	if _, err := h.cfg.Store.Tasks(nodeScope("grok"), viewer).Create(owner, task); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	h.tasks(ctx, "grok")

	got, err := h.tasks(t.Context(), "grok").Get(owner, "t1")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.Task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("Get() state = %v, want %v", got.Task.Status.State, a2a.TaskStateFailed)
	}
}

func TestRetryWaitsForFirstEvent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		firstErr      error
		wantFirst     int
		wantDuplicate bool
		wantApplied   int
	}{
		{name: "first applied", wantFirst: http.StatusOK, wantDuplicate: true, wantApplied: 1},
		{name: "first failed", firstErr: errors.New("boom"), wantFirst: http.StatusConflict, wantApplied: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := New(t.Context(), Config{})
			w := openTask(t, h, "t1")
			defer h.closeTask("t1", w)
			ev := mailboxapi.Event{IdempotencyKey: "k1", State: "working", Text: "on it"}

			first := make(chan int, 1)
			go func() {
				code, _ := postEvent(t, h, "grok", "t1", ev)
				first <- code
			}()
			d := <-w.events
			type result struct {
				code int
				res  mailboxapi.EventResult
			}
			retry := make(chan result, 1)
			go func() {
				code, res := postEvent(t, h, "grok", "t1", ev)
				retry <- result{code, res}
			}()
			select {
			case r := <-retry:
				t.Fatalf("handleEvent() retry = %d, %+v before the first event was applied, want it to wait", r.code, r.res)
			case <-time.After(100 * time.Millisecond):
			}
			d.result <- tc.firstErr
			if got := <-first; got != tc.wantFirst {
				t.Fatalf("handleEvent() first status = %d, want %d", got, tc.wantFirst)
			}
			applied := 1
			select {
			case d := <-w.events:
				applied++
				d.result <- nil
			case r := <-retry:
				retry <- r
			}
			r := <-retry
			if r.code != http.StatusOK || r.res.Duplicate != tc.wantDuplicate {
				t.Fatalf("handleEvent() retry = %d, Duplicate %v, want %d, Duplicate %v", r.code, r.res.Duplicate, http.StatusOK, tc.wantDuplicate)
			}
			if applied != tc.wantApplied {
				t.Fatalf("events applied = %d, want %d", applied, tc.wantApplied)
			}
		})
	}
}

func TestForgetDropsNode(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	handler := h.Handler("grok")
	h.wake("grok", mailboxapi.Envelope{Kind: mailboxapi.KindPing})
	w := openTask(t, h, "t1")
	defer h.closeTask("t1", w)

	h.Forget("grok")

	select {
	case <-w.done:
	default:
		t.Fatalf("Forget() kept the open task waiting")
	}
	if waiting, open := h.Mailbox("grok"); waiting != 0 || open != 0 {
		t.Fatalf("Mailbox() after Forget() = %d, %d, want 0, 0", waiting, open)
	}
	r := httptest.NewRequest(http.MethodGet, "/mailbox/api/inbox?all=1", nil)
	rec := httptest.NewRecorder()
	h.handleInbox(rec, r, "", store.Node{ID: "grok"})
	var inbox mailboxapi.Inbox
	if err := json.Unmarshal(rec.Body.Bytes(), &inbox); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if len(inbox.Entries) != 0 {
		t.Fatalf("handleInbox() after Forget() = %+v, want no entries", inbox.Entries)
	}
	if h.Handler("grok") == handler {
		t.Fatalf("Handler() after Forget() returned the handler of the removed node")
	}
}

func TestOpenTaskCaps(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	send := func(p auth.Principal) error {
		ctx := auth.WithPrincipal(t.Context(), p)
		msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))
		_, err := h.Handler("grok").SendMessage(ctx, &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
		return err
	}
	caller := func(i int) auth.Principal {
		return auth.Principal{ID: fmt.Sprintf("pair:caller%d", i), Role: auth.RoleMember}
	}
	for i := range maxNodeOpenTasks / maxCallerOpenTasks {
		for range maxCallerOpenTasks {
			if err := send(caller(i)); err != nil {
				t.Fatalf("SendMessage() as %s error = %v", caller(i).ID, err)
			}
		}
		if err := send(caller(i)); err == nil {
			t.Fatalf("SendMessage() as %s past its cap error = nil, want an error", caller(i).ID)
		}
	}
	if err := send(caller(maxNodeOpenTasks)); err == nil {
		t.Fatalf("SendMessage() past the node cap error = nil, want an error")
	}
	if err := send(auth.Owner()); err != nil {
		t.Fatalf("SendMessage() as owner error = %v", err)
	}

	var finished a2a.TaskID
	h.mu.Lock()
	for id, w := range h.open {
		if w.caller == caller(0).ID {
			finished = id
			break
		}
	}
	h.mu.Unlock()
	if code, _ := postEvent(t, h, "grok", finished, mailboxapi.Event{State: "completed", Text: "done"}); code != http.StatusOK {
		t.Fatalf("handleEvent() status = %d, want %d", code, http.StatusOK)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := send(caller(0))
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SendMessage() after a task finished error = %v, want nil", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, open := h.Mailbox("grok"); open != maxNodeOpenTasks+1 {
		t.Fatalf("Mailbox() open = %d, want %d", open, maxNodeOpenTasks+1)
	}
}

// unreachableWebhook is a URL nothing answers at. The port of a closed
// server can go to a listener of another test, so it is port 1, which
// nothing listens on.
const unreachableWebhook = "http://127.0.0.1:1"

func TestPostWebhookErrorHidesSecrets(t *testing.T) {
	t.Parallel()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad key s3cret", http.StatusUnauthorized)
	}))
	t.Cleanup(failing.Close)
	tests := []struct {
		name    string
		webhook string
	}{
		{name: "error status", webhook: failing.URL + "/hook?key=s3cret"},
		{name: "unreachable", webhook: unreachableWebhook + "/hook?key=s3cret"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := postWebhook(t.Context(), egressrules.Transport(tc.webhook), store.Node{ID: "grok", Webhook: tc.webhook}, "wake_1", []byte("{}"))
			if err == nil || strings.Contains(err.Error(), "s3cret") {
				t.Fatalf("postWebhook() error = %v, want an error without the secret", err)
			}
		})
	}
}

func TestPostWebhookRedirects(t *testing.T) {
	t.Parallel()
	type result struct {
		header http.Header
		body   string
	}
	target := func(t *testing.T) (*httptest.Server, chan result) {
		t.Helper()
		got := make(chan result, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("reading the redirected wake: %v", err)
			}
			got <- result{header: r.Header.Clone(), body: string(body)}
		}))
		t.Cleanup(srv.Close)
		return srv, got
	}
	tests := []struct {
		name        string
		sameHost    bool
		wantHeaders bool
	}{
		{name: "same host keeps the headers", sameHost: true, wantHeaders: true},
		{name: "other host drops the headers"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			final, got := target(t)
			mux := http.NewServeMux()
			origin := httptest.NewServer(mux)
			t.Cleanup(origin.Close)
			mux.HandleFunc("/hook", func(w http.ResponseWriter, r *http.Request) {
				dest := final.URL + "/final"
				if tc.sameHost {
					dest = origin.URL + "/final"
				}
				http.Redirect(w, r, dest, http.StatusTemporaryRedirect)
			})
			mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
				final.Config.Handler.ServeHTTP(w, r)
			})
			node := store.Node{ID: "grok", Secret: "s", Webhook: origin.URL + "/hook", Headers: map[string]string{"Authorization": "Bearer hook", "X-Api-Key": "k"}}

			if err := postWebhook(t.Context(), egressrules.Transport(node.Webhook), node, "wake_1", []byte(`{"a":1}`)); err != nil {
				t.Fatalf("postWebhook() error = %v", err)
			}

			res := <-got
			if res.body != `{"a":1}` {
				t.Fatalf("redirected wake body = %q, want it kept", res.body)
			}
			if got := res.header.Get(mailboxapi.WakeHeader); got != "wake_1" {
				t.Fatalf("redirected wake %s = %q, want wake_1", mailboxapi.WakeHeader, got)
			}
			for _, name := range []string{"Authorization", "X-Api-Key", mailboxapi.SignatureHeader} {
				if has := res.header.Get(name) != ""; has != tc.wantHeaders {
					t.Fatalf("redirected wake has %s = %v, want %v", name, has, tc.wantHeaders)
				}
			}
		})
	}
}

func TestWakeClientRefusesRedirectFromHTTPSToHTTP(t *testing.T) {
	t.Parallel()
	req := func(u string) *http.Request {
		t.Helper()
		parsed, err := url.Parse(u)
		if err != nil {
			t.Fatalf("url.Parse(%q) error = %v", u, err)
		}
		return &http.Request{URL: parsed, Header: http.Header{}}
	}
	c := wakeClient(store.Node{ID: "grok", Webhook: "https://hook.example/wake"}, egressrules.Transport("https://hook.example/wake"))

	err := c.CheckRedirect(req("http://hook.example/wake"), []*http.Request{req("https://hook.example/wake")})

	if !errors.Is(err, egressrules.ErrInsecureRedirect) {
		t.Fatalf("wakeClient().CheckRedirect() error = %v, want %v", err, egressrules.ErrInsecureRedirect)
	}
}

func TestWakeLastErrorIsGeneric(t *testing.T) {
	t.Parallel()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad key", http.StatusUnauthorized)
	}))
	t.Cleanup(failing.Close)
	tests := []struct {
		name    string
		webhook string
		want    string
	}{
		{name: "error status", webhook: failing.URL + "/hook", want: "webhook returned 401 Unauthorized"},
		{name: "unreachable", webhook: unreachableWebhook + "/hook", want: errWakeUnreachable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			if err := st.PutNode(t.Context(), store.Node{ID: "grok", Name: "grok", Webhook: tc.webhook, Secret: "s"}); err != nil {
				t.Fatalf("store.PutNode() error = %v", err)
			}
			h := New(t.Context(), Config{Store: st, WebhookRetries: []time.Duration{0}, BaseURL: func() string { return "http://agent.example" }})
			t.Cleanup(h.Stop)

			entry := h.wake("grok", mailboxapi.Envelope{Kind: mailboxapi.KindPing})

			deadline := time.Now().Add(10 * time.Second)
			for {
				h.mu.Lock()
				attempts, got := entry.Attempts, entry.LastError
				h.mu.Unlock()
				if attempts > 0 {
					if got != tc.want {
						t.Fatalf("wake LastError = %q, want %q", got, tc.want)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("wake made no attempt within 10s")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestWakesReuseTheConnectionToTheWebhook(t *testing.T) {
	t.Parallel()
	var conns atomic.Int32
	hook := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("reading the wake error = %v", err)
		}
	}))
	hook.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	hook.Start()
	t.Cleanup(hook.Close)
	st := storetest.Open(t)
	if err := st.PutNode(t.Context(), store.Node{ID: "grok", Name: "grok", Webhook: hook.URL, Secret: "s"}); err != nil {
		t.Fatalf("store.PutNode() error = %v", err)
	}
	h := New(t.Context(), Config{Store: st, WebhookRetries: []time.Duration{0}, BaseURL: func() string { return "http://agent.example" }})
	t.Cleanup(h.Stop)

	for range 2 {
		entry := h.wake("grok", mailboxapi.Envelope{Kind: mailboxapi.KindPing})
		waitDelivered(t, h, entry)
	}

	if got := conns.Load(); got != 1 {
		t.Fatalf("connections to the webhook = %d, want 1", got)
	}
}

func waitDelivered(t *testing.T, h *Host, entry *inboxEntry) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		h.mu.Lock()
		delivered, lastErr := entry.Delivered, entry.LastError
		h.mu.Unlock()
		if delivered {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("wake not delivered within 10s, last error %q", lastErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStopWaitsForWakeDeliveries(t *testing.T) {
	t.Parallel()
	arrived := make(chan struct{})
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("reading the wake error = %v", err)
		}
		close(arrived)
		<-r.Context().Done()
	}))
	defer hook.Close()
	st := storetest.Open(t)
	if err := st.PutNode(t.Context(), store.Node{ID: "grok", Name: "grok", Webhook: hook.URL, Secret: "s"}); err != nil {
		t.Fatalf("store.PutNode() error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	h := New(ctx, Config{Store: st, WebhookRetries: []time.Duration{0}, BaseURL: func() string { return "http://agent.example" }})
	entry := h.wake("grok", mailboxapi.Envelope{Kind: mailboxapi.KindPing})
	<-arrived

	cancel()
	h.Stop()

	h.mu.Lock()
	attempts := entry.Attempts
	h.mu.Unlock()
	if attempts != 1 {
		t.Fatalf("wake attempts after Stop() = %d, want 1", attempts)
	}
	if got := h.wake("grok", mailboxapi.Envelope{Kind: mailboxapi.KindPing}); got.Attempts != 0 {
		t.Fatalf("wake after Stop() attempts = %d, want 0", got.Attempts)
	}
}

func TestHandlePeers(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t)
	for _, n := range []store.Node{
		{ID: "muse", Name: "muse", Description: "Mom's Muse", Webhook: "https://muse.example/hook", Secret: "s1"},
		{ID: "instinct", Name: "instinct", Description: "Sister's Instinct", Webhook: "https://instinct.example/hook", Secret: "s2"},
		{ID: "private", Name: "private", Description: "Not advertised", Webhook: "https://private.example/hook", Secret: "s3"},
		{ID: "alpha", Name: "alpha", Description: "Alpha node", Webhook: "https://alpha.example/hook", Secret: "s4"},
	} {
		if err := st.PutNode(t.Context(), n); err != nil {
			t.Fatalf("store.PutNode(%s) error = %v", n.ID, err)
		}
	}
	advertised := map[string]bool{"muse": true, "instinct": true, "alpha": true}
	cfg := &agentdir.Config{
		Name:        "assistant",
		Description: "Personal assistant",
		Card: agentdir.CardConfig{
			Skills: []agentdir.CardSkill{
				{ID: "mail-cousin", Name: "Mail cousin", Description: "Emails Cousin Sam."},
				{ID: "plan"},
			},
		},
	}
	h := New(t.Context(), Config{
		Store:      st,
		Viewer:     viewer,
		Runtime:    agentdir.NewRuntime(agentdir.Dir{}, cfg, nil),
		BaseURL:    func() string { return "https://assistant.example.com/" },
		Advertised: func(id string) bool { return advertised[id] },
	})
	t.Cleanup(h.Stop)

	r := httptest.NewRequest(http.MethodGet, "/mailbox/api/peers", nil)
	w := httptest.NewRecorder()
	h.handlePeers(w, r, "https://assistant.example.com/", store.Node{ID: "muse", Name: "muse"})

	if w.Code != http.StatusOK {
		t.Fatalf("handlePeers() status = %d, want %d (%s)", w.Code, http.StatusOK, w.Body.String())
	}
	var got mailboxapi.Peers
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	want := mailboxapi.Peers{
		Peers: []mailboxapi.Peer{
			{
				Name:        "assistant",
				URL:         "https://assistant.example.com",
				Description: "Personal assistant",
				Skills: []mailboxapi.PeerSkill{
					{ID: "mail-cousin", Name: "Mail cousin", Description: "Emails Cousin Sam."},
					{ID: "plan", Name: "plan"},
				},
			},
			{
				Name:        "alpha",
				URL:         "https://assistant.example.com/n/alpha",
				Description: "Alpha node",
				Skills:      []mailboxapi.PeerSkill{nodePeerSkill("alpha")},
			},
			{
				Name:        "instinct",
				URL:         "https://assistant.example.com/n/instinct",
				Description: "Sister's Instinct",
				Skills:      []mailboxapi.PeerSkill{nodePeerSkill("instinct")},
			},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("handlePeers() wrong result (-want +got) diff = %s", diff)
	}
}

func nodePeerSkill(name string) mailboxapi.PeerSkill {
	return mailboxapi.PeerSkill{ID: "node", Name: name, Description: "Works asynchronously: a task stays submitted until the agent wakes up."}
}

func TestHandlePeersDefaults(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t)
	for _, n := range []store.Node{
		{ID: "node1", Name: "node1", Webhook: "https://node1.example/hook", Secret: "s1"},
		{ID: "node2", Name: "node2", Webhook: "https://node2.example/hook", Secret: "s2"},
	} {
		if err := st.PutNode(t.Context(), n); err != nil {
			t.Fatalf("store.PutNode(%s) error = %v", n.ID, err)
		}
	}
	h := New(t.Context(), Config{
		Store:      st,
		Viewer:     viewer,
		Runtime:    agentdir.NewRuntime(agentdir.Dir{}, &agentdir.Config{Name: "coder", Harness: "opencode"}, nil),
		BaseURL:    func() string { return "https://coder.example.com/" },
		Advertised: func(id string) bool { return id == "node2" },
	})
	t.Cleanup(h.Stop)

	r := httptest.NewRequest(http.MethodGet, "/mailbox/api/peers", nil)
	w := httptest.NewRecorder()
	h.handlePeers(w, r, "https://coder.example.com/", store.Node{ID: "node1", Name: "node1"})

	var got mailboxapi.Peers
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) error = %v", w.Body.String(), err)
	}
	want := mailboxapi.Peers{Peers: []mailboxapi.Peer{
		{
			Name:        "coder",
			URL:         "https://coder.example.com",
			Description: "coder is an opencode coding agent reached through `a2a-serve`.",
			Skills:      []mailboxapi.PeerSkill{{ID: "coding", Name: "Coding agent", Description: "Works in its project workspace with opencode."}},
		},
		{
			Name:        "node2",
			URL:         "https://coder.example.com/n/node2",
			Description: "node2 is a webhook node hosted by coder.",
			Skills:      []mailboxapi.PeerSkill{nodePeerSkill("node2")},
		},
	}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("handlePeers() wrong result (-want +got) diff = %s", diff)
	}
}

func sendMessage(t *testing.T, h *Host, p auth.Principal, msg *a2a.Message) (*a2a.Task, error) {
	t.Helper()
	ctx := auth.WithPrincipal(t.Context(), p)
	res, err := h.Handler("grok").SendMessage(ctx, &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	if err != nil {
		return nil, err
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		t.Fatalf("SendMessage() = %T, want a task", res)
	}
	return task, nil
}

func TestEventIsSavedWhenAnswered(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	task, err := sendMessage(t, h, auth.Owner(), a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi")))
	if err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}
	const steps = 50
	for i := range steps {
		if code, _ := postEvent(t, h, "grok", task.ID, mailboxapi.Event{State: "working", Text: fmt.Sprintf("step %d", i)}); code != http.StatusOK {
			t.Fatalf("handleEvent() status = %d, want %d", code, http.StatusOK)
		}
	}
	if code, _ := postEvent(t, h, "grok", task.ID, mailboxapi.Event{State: "completed", Text: "done"}); code != http.StatusOK {
		t.Fatalf("handleEvent() status = %d, want %d", code, http.StatusOK)
	}

	got, err := h.tasks(t.Context(), "grok").Get(auth.WithPrincipal(t.Context(), auth.Owner()), task.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.Task.Status.State != a2a.TaskStateCompleted || len(got.Task.Artifacts) != 1 || len(got.Task.History) != steps+1 {
		t.Fatalf("Get() = state %v, %d artifacts, %d messages, want %v, 1 artifact, %d messages", got.Task.Status.State, len(got.Task.Artifacts), len(got.Task.History), a2a.TaskStateCompleted, steps+1)
	}
}

func TestNodeCallerChecks(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	anna := auth.Principal{ID: "pair:anna", Role: auth.RoleMember}
	ownerTask, err := sendMessage(t, h, auth.Owner(), a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi")))
	if err != nil {
		t.Fatalf("SendMessage() as owner error = %v", err)
	}
	annaTask, err := sendMessage(t, h, anna, a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi")))
	if err != nil {
		t.Fatalf("SendMessage() as member error = %v", err)
	}
	inContext := func(contextID string) *a2a.Message {
		msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("more"))
		msg.ContextID = contextID
		return msg
	}
	toTask := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("more"))
	toTask.TaskID = ownerTask.ID
	tests := []struct {
		name    string
		caller  auth.Principal
		msg     *a2a.Message
		wantErr error
	}{
		{name: "member in another caller's conversation", caller: anna, msg: inContext(ownerTask.ContextID), wantErr: a2a.ErrUnauthorized},
		{name: "member to another caller's running task", caller: anna, msg: toTask, wantErr: a2a.ErrTaskNotFound},
		{name: "member past the hop limit", caller: auth.Principal{ID: "pair:anna", Role: auth.RoleMember, Identity: auth.Identity{Hops: auth.MaxHops + 1}}, msg: inContext(""), wantErr: a2a.ErrUnauthorized},
		{name: "member in own conversation", caller: anna, msg: inContext(annaTask.ContextID)},
		{name: "owner in a member's conversation", caller: auth.Owner(), msg: inContext(annaTask.ContextID)},
		{name: "hosting agent in another caller's conversation", caller: auth.Principal{ID: "agent:assistant", Role: auth.RoleMember, Identity: auth.Identity{Network: network.ListenerHarness}}, msg: inContext(ownerTask.ContextID)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := sendMessage(t, h, tc.caller, tc.msg)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) {
				t.Fatalf("SendMessage() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// readRecorder is a request body that records whether it was read.
type readRecorder struct {
	r    io.Reader
	read atomic.Bool
}

func (b *readRecorder) Read(p []byte) (int, error) {
	b.read.Store(true)
	return b.r.Read(p)
}

func TestNodeRefusesCallersBeforeReadingTheBody(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t)
	if err := st.PutNode(t.Context(), store.Node{ID: "grok", Name: "grok", Webhook: unreachableWebhook, Secret: "s"}); err != nil {
		t.Fatalf("store.PutNode() error = %v", err)
	}
	h := New(t.Context(), Config{
		Store:   st,
		Viewer:  viewer,
		Runtime: agentdir.NewRuntime(agentdir.Dir{}, &agentdir.Config{Name: "assistant"}, nil),
		BaseURL: func() string { return "https://assistant.example.com" },
		A2ARoute: func(_ string, admit func(http.Handler) http.Handler, next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := auth.Principal{ID: r.Header.Get("X-Caller"), Role: r.Header.Get("X-Role")}
				read := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if _, err := io.ReadAll(r.Body); err != nil {
						t.Errorf("reading the body error = %v", err)
					}
					next.ServeHTTP(w, r)
				})
				admit(read).ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
			})
		},
		WebhookRetries: []time.Duration{0},
	})
	t.Cleanup(h.Stop)
	mux := http.NewServeMux()
	h.Register(mux, "private", func(*http.Request) string { return "https://assistant.example.com" }, func(_ string, h http.Handler) http.Handler { return h })
	tests := []struct {
		name       string
		path       string
		role       string
		wantStatus string
	}{
		{name: "guest over JSON-RPC", path: "/n/grok/", role: auth.RoleGuest},
		{name: "member of a node that isn't advertised over REST", path: "/n/grok/message:send", role: auth.RoleMember, wantStatus: "PERMISSION_DENIED"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const msg = `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hi"}]}}}`
			body := &readRecorder{r: strings.NewReader(msg)}
			r := httptest.NewRequest(http.MethodPost, tc.path, body)
			r.ContentLength = int64(len(msg))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Caller", "pair:anna")
			r.Header.Set("X-Role", tc.role)
			w := httptest.NewRecorder()

			mux.ServeHTTP(w, r)

			if w.Code != http.StatusForbidden || w.Header().Get("Connection") != "close" {
				t.Fatalf("POST %s = %d, Connection %q, want %d, close: %s", tc.path, w.Code, w.Header().Get("Connection"), http.StatusForbidden, w.Body)
			}
			if body.read.Load() {
				t.Fatalf("POST %s read the body of a caller who may not call the node", tc.path)
			}
			if !strings.Contains(w.Body.String(), errNodeCaller) || !strings.Contains(w.Body.String(), tc.wantStatus) {
				t.Fatalf("POST %s body = %s, want %q and %q", tc.path, w.Body, errNodeCaller, tc.wantStatus)
			}
		})
	}
}

func TestEventIdempotencyKeyLimits(t *testing.T) {
	t.Parallel()
	h := New(t.Context(), Config{})
	w := openTask(t, h, "t1")
	defer h.closeTask("t1", w)
	go func() {
		for {
			select {
			case d := <-w.events:
				d.result <- nil
			case <-w.done:
				return
			}
		}
	}()
	if code, _ := postEvent(t, h, "grok", "t1", mailboxapi.Event{IdempotencyKey: strings.Repeat("k", a2alimit.MaxID+1), State: "working"}); code != http.StatusBadRequest {
		t.Fatalf("handleEvent() with a long key status = %d, want %d", code, http.StatusBadRequest)
	}
	key := func(i int) string { return fmt.Sprintf("k%d", i) }
	for i := range maxTurnKeys + 1 {
		if code, _ := postEvent(t, h, "grok", "t1", mailboxapi.Event{IdempotencyKey: key(i), State: "working"}); code != http.StatusOK {
			t.Fatalf("handleEvent(%s) status = %d, want %d", key(i), code, http.StatusOK)
		}
	}
	if _, res := postEvent(t, h, "grok", "t1", mailboxapi.Event{IdempotencyKey: key(maxTurnKeys), State: "working"}); !res.Duplicate {
		t.Fatalf("handleEvent() with the newest key Duplicate = false, want true")
	}
	if _, res := postEvent(t, h, "grok", "t1", mailboxapi.Event{IdempotencyKey: key(0), State: "working"}); res.Duplicate {
		t.Fatalf("handleEvent() with an evicted key Duplicate = true, want false")
	}
}

func TestInboxReadsMessagesFromTheTaskStore(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello"))
	if _, err := sendMessage(t, h, auth.Owner(), msg); err != nil {
		t.Fatalf("SendMessage() error = %v", err)
	}
	var inbox mailboxapi.Inbox
	deadline := time.Now().Add(5 * time.Second)
	for len(inbox.Entries) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("handleInbox() has no entries, want the wake of the task")
		}
		time.Sleep(10 * time.Millisecond)
		rec := httptest.NewRecorder()
		h.handleInbox(rec, httptest.NewRequest(http.MethodGet, "/mailbox/api/inbox", nil), "", store.Node{ID: "grok"})
		if err := json.Unmarshal(rec.Body.Bytes(), &inbox); err != nil {
			t.Fatalf("json.Unmarshal() error = %v", err)
		}
	}
	got := inbox.Entries[0].Envelope
	if got.Message == nil || got.Message.ID != msg.ID || got.Text != "hello" {
		t.Fatalf("handleInbox() envelope message = %+v, text %q, want message %s with text %q", got.Message, got.Text, msg.ID, "hello")
	}
	h.mu.Lock()
	kept := h.inbox["grok"][0].Envelope
	h.mu.Unlock()
	if kept.Message != nil || kept.Text != "" {
		t.Fatalf("inbox keeps message %+v, text %q in memory, want neither", kept.Message, kept.Text)
	}
}

func TestRetryAfterTimeoutWaitsForFirstEvent(t *testing.T) {
	t.Parallel()
	h := New(t.Context(), Config{})
	w := openTask(t, h, "t1")
	defer h.closeTask("t1", w)
	ev := mailboxapi.Event{IdempotencyKey: "k1", State: "working", Text: "on it"}
	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() {
		_, err := h.postEvent(ctx, "grok", "t1", ev)
		first <- err
	}()
	d := <-w.events
	cancel()
	if err := <-first; err == nil {
		t.Fatalf("postEvent() with a canceled request error = nil, want an error")
	}
	retry := make(chan mailboxapi.EventResult, 1)
	go func() {
		res, err := h.postEvent(t.Context(), "grok", "t1", ev)
		if err != nil {
			t.Errorf("postEvent() retry error = %v", err)
		}
		retry <- res
	}()
	d.result <- nil
	select {
	case d := <-w.events:
		d.result <- nil
		t.Fatalf("postEvent() retry applied the event again, want a duplicate")
	case res := <-retry:
		if !res.Duplicate {
			t.Fatalf("postEvent() retry Duplicate = false, want true")
		}
	}
}
