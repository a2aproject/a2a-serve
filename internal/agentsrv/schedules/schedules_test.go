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

package schedules

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/agenterr"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/chat"
	"github.com/a2aproject/a2a-serve/internal/auth"
	"github.com/a2aproject/a2a-serve/internal/messenger"
	"github.com/a2aproject/a2a-serve/internal/pairapi"
	"github.com/a2aproject/a2a-serve/internal/schedule"
	"github.com/a2aproject/a2a-serve/internal/store"
	"github.com/a2aproject/a2a-serve/internal/store/storetest"
)

// fakeTurns records the turns schedules post, which tests accept or refuse.
type fakeTurns struct {
	mu     sync.Mutex
	posted []chat.PostedTurn
}

func (f *fakeTurns) InjectTurn(_ context.Context, t chat.PostedTurn) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = append(f.posted, t)
	return nil
}

// DropPosted refuses the posted turns with key, as a dropped turn is.
func (f *fakeTurns) DropPosted(key string) {
	f.mu.Lock()
	var dropped []chat.PostedTurn
	for _, t := range f.posted {
		if t.Key == key {
			dropped = append(dropped, t)
		}
	}
	f.mu.Unlock()
	for _, t := range dropped {
		t.Accept(chat.ErrTurnDropped)
	}
}

func (f *fakeTurns) ContextOf(context.Context, string, messenger.ConvKey) (string, error) {
	return "", errors.New("no chats")
}

// turns returns the turns posted so far.
func (f *fakeTurns) turns() []chat.PostedTurn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posted)
}

// noMessengers is a server without running messengers.
type noMessengers struct{}

func (noMessengers) Messenger(string) messenger.Messenger { return nil }

type schedulesFixture struct {
	ctx   context.Context
	store *store.Store
	turns *fakeTurns
	sc    *Runner
}

func newSchedulesFixture(t *testing.T) *schedulesFixture {
	t.Helper()
	st := storetest.Open(t)
	chain := &auth.Chain{Store: st, Policy: func() auth.Policy { return auth.Policy{} }}
	turns := &fakeTurns{}
	sc := New(t.Context(), Deps{Store: st, Turns: turns, Supervisor: noMessengers{}, Chain: chain, Now: time.Now})
	return &schedulesFixture{ctx: t.Context(), store: st, turns: turns, sc: sc}
}

func (fx *schedulesFixture) addSchedule(t *testing.T, s store.Schedule) {
	t.Helper()
	fx.addScheduleAs(t, s, auth.OwnerID)
}

func (fx *schedulesFixture) addScheduleAs(t *testing.T, s store.Schedule, user string) {
	t.Helper()
	s.Prompt, s.UserID, s.CreatedBy = "x", user, user
	s.Conversation, s.ContextID = schedule.ThreadSame, "c-schedule"
	if err := fx.store.AddSchedule(fx.ctx, s); err != nil {
		t.Fatalf("AddSchedule() error = %v", err)
	}
}

func (fx *schedulesFixture) schedule(t *testing.T, name string) store.Schedule {
	t.Helper()
	s, err := fx.store.Schedule(fx.ctx, name)
	if err != nil {
		t.Fatalf("Schedule(%s) error = %v", name, err)
	}
	return s
}

func TestSchedulesOneTimeRunEndsWhenItsTurnIsAccepted(t *testing.T) {
	t.Parallel()
	fx := newSchedulesFixture(t)
	due := time.Now().Add(-time.Minute).Truncate(time.Second)
	fx.addSchedule(t, store.Schedule{Name: "once", At: due, NextRun: due})

	fx.sc.RunDue(fx.ctx)
	fx.sc.RunDue(fx.ctx)

	posted := fx.turns.turns()
	if len(posted) != 1 {
		t.Fatalf("turns posted while the first waits = %d, want 1", len(posted))
	}
	if got := fx.schedule(t, "once"); !got.NextRun.Equal(due) {
		t.Fatalf("Schedule() while its turn is held = %+v, want it still due at %v", got, due)
	}
	posted[0].Accept(nil)
	if _, err := fx.store.Schedule(fx.ctx, "once"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Schedule() after its turn was accepted error = %v, want %v", err, store.ErrNotFound)
	}
}

func TestSchedulesRecordErrorHints(t *testing.T) {
	t.Parallel()
	fx := newSchedulesFixture(t)
	due := time.Now().Add(-time.Minute).Truncate(time.Second)
	fx.addSchedule(t, store.Schedule{Name: "hourly", Cron: "@hourly", NextRun: due})

	fx.sc.RunDue(fx.ctx)
	fx.turns.turns()[0].Accept(agenterr.WithHint(agenterr.Invalidf("anna has no chat on telegram"), agenterr.HintLinkChat, "anna"))

	want := "anna has no chat on telegram: link it with a code from `a2a-serve pair invite anna`"
	if got := fx.schedule(t, "hourly").LastError; got != want {
		t.Fatalf("Schedule().LastError = %q, want %q", got, want)
	}
}

func TestSchedulesRetryRefusedRuns(t *testing.T) {
	t.Parallel()
	due := time.Now().Add(-time.Minute).Truncate(time.Second)
	tests := []struct {
		name    string
		sched   store.Schedule
		wantDue bool
	}{
		{name: "one-time", sched: store.Schedule{Name: "once", At: due, NextRun: due}, wantDue: true},
		{name: "recurring", sched: store.Schedule{Name: "hourly", Cron: "@hourly", NextRun: due}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newSchedulesFixture(t)
			fx.addSchedule(t, tc.sched)

			fx.sc.RunDue(fx.ctx)
			fx.turns.turns()[0].Accept(errors.New("the agent is not running"))

			if got := fx.schedule(t, tc.sched.Name).LastError; !strings.Contains(got, "the agent is not running") {
				t.Fatalf("Schedule().LastError after a failed send = %q, want the failure", got)
			}
			if due := !fx.schedule(t, tc.sched.Name).NextRun.After(time.Now()); due != tc.wantDue {
				t.Fatalf("Schedule() after a failed send is due = %v, want %v", due, tc.wantDue)
			}
			fx.sc.RunDue(fx.ctx)
			fx.sc.RunDue(fx.ctx)
			posted := fx.turns.turns()
			if got := len(posted); got != 2 {
				t.Fatalf("turns posted after the next checks = %d, want 2", got)
			}
			posted[1].Accept(nil)
			fx.sc.RunDue(fx.ctx)
			if got := len(fx.turns.turns()); got != 2 {
				t.Fatalf("turns posted after the retry was accepted = %d, want 2", got)
			}
		})
	}
}

func TestSchedulesRecreatedScheduleDoesNotRetryTheDroppedRun(t *testing.T) {
	t.Parallel()
	fx := newSchedulesFixture(t)
	due := time.Now().Add(-time.Minute).Truncate(time.Second)
	fx.addSchedule(t, store.Schedule{Name: "hourly", Cron: "@hourly", NextRun: due})
	fx.sc.RunDue(fx.ctx)

	if err := fx.sc.Service().Remove(fx.ctx, "hourly", auth.Owner()); err != nil {
		t.Fatalf("Service.Remove() error = %v", err)
	}
	fx.addSchedule(t, store.Schedule{Name: "hourly", Cron: "@hourly", NextRun: time.Now().Add(time.Hour)})
	fx.sc.RunDue(fx.ctx)

	if got := len(fx.turns.turns()); got != 1 {
		t.Fatalf("turns posted after the schedule was made again = %d, want 1", got)
	}
}

func TestSchedulesOneTimeRunShowsOnlyTheFirstRefusal(t *testing.T) {
	t.Parallel()
	fx := newSchedulesFixture(t)
	due := time.Now().Add(-time.Minute).Truncate(time.Second)
	fx.addSchedule(t, store.Schedule{Name: "once", At: due, NextRun: due})

	fx.sc.RunDue(fx.ctx)
	fx.turns.turns()[0].Accept(errors.New("anna has 8 unfinished tasks"))
	fx.sc.RunDue(fx.ctx)
	fx.turns.turns()[1].Accept(errors.New("anna has 8 unfinished tasks"))
	fx.sc.RunDue(fx.ctx)

	var got []bool
	for _, p := range fx.turns.turns() {
		got = append(got, p.Quiet)
	}
	if diff := cmp.Diff([]bool{false, true, true}, got); diff != "" {
		t.Fatalf("Quiet of the turns posted after each refusal wrong (-want +got) diff = %s", diff)
	}
}

func TestSchedulesPostDueRunWhileARetryWaits(t *testing.T) {
	t.Parallel()
	fx := newSchedulesFixture(t)
	due := time.Now().Add(-time.Minute).Truncate(time.Second)
	fx.addSchedule(t, store.Schedule{Name: "hourly", Cron: "@hourly", NextRun: due})
	fx.sc.RunDue(fx.ctx)
	fx.turns.turns()[0].Accept(errors.New("anna has 8 unfinished tasks"))
	fx.sc.RunDue(fx.ctx)
	if posted := fx.turns.turns(); len(posted) != 2 || !posted[1].Quiet {
		t.Fatalf("turns posted after the refusal = %+v, want a quiet retry", posted)
	}

	if err := fx.store.SetScheduleNextRun(fx.ctx, "hourly", due); err != nil {
		t.Fatalf("SetScheduleNextRun() error = %v", err)
	}
	fx.sc.RunDue(fx.ctx)

	if err := fx.store.SetScheduleNextRun(fx.ctx, "hourly", due); err != nil {
		t.Fatalf("SetScheduleNextRun() error = %v", err)
	}
	fx.sc.RunDue(fx.ctx)

	posted := fx.turns.turns()
	if len(posted) != 4 || posted[2].Key != posted[1].Key || posted[3].Key != posted[1].Key {
		t.Fatalf("turns posted once two more runs are due = %d, want both runs posted with the key of the waiting retry", len(posted))
	}
	if next := fx.schedule(t, "hourly").NextRun; !next.After(time.Now()) {
		t.Fatalf("Schedule().NextRun = %v, want the next time after the due runs", next)
	}
	for _, p := range posted[1:] {
		p.Accept(nil)
	}
	fx.sc.RunDue(fx.ctx)
	if got := len(fx.turns.turns()); got != 4 {
		t.Fatalf("turns posted after the merged retry was accepted = %d, want 4", got)
	}
}

func TestSchedulesDueRunReplacesARefusedRun(t *testing.T) {
	t.Parallel()
	fx := newSchedulesFixture(t)
	due := time.Now().Add(-time.Minute).Truncate(time.Second)
	fx.addSchedule(t, store.Schedule{Name: "hourly", Cron: "@hourly", NextRun: due})
	fx.sc.RunDue(fx.ctx)
	fx.turns.turns()[0].Accept(errors.New("anna has 8 unfinished tasks"))
	if err := fx.store.SetScheduleNextRun(fx.ctx, "hourly", due); err != nil {
		t.Fatalf("SetScheduleNextRun() error = %v", err)
	}

	fx.sc.RunDue(fx.ctx)
	fx.sc.RunDue(fx.ctx)

	posted := fx.turns.turns()
	if len(posted) != 2 || posted[1].Quiet {
		t.Fatalf("turns posted = %+v, want the due run in place of the retry", posted)
	}
}

func TestSchedulesStopRetryingWhenTheUserLosesAccess(t *testing.T) {
	t.Parallel()
	due := time.Now().Add(-time.Minute).Truncate(time.Second)
	tests := []struct {
		name         string
		sched        store.Schedule
		refuseFirst  bool
		wantNextZero bool
	}{
		{name: "recurring", sched: store.Schedule{Name: "hourly", Cron: "@hourly", NextRun: due}, refuseFirst: true},
		{name: "one-time", sched: store.Schedule{Name: "once", At: due, NextRun: due}, wantNextZero: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newSchedulesFixture(t)
			if _, err := fx.store.EnsurePairing(fx.ctx, store.Pairing{Name: "anna", Kind: pairapi.PairingPerson, Role: auth.RoleMember}); err != nil {
				t.Fatalf("store.EnsurePairing() error = %v", err)
			}
			fx.addScheduleAs(t, tt.sched, "pair:anna")
			wantTurns := 0
			if tt.refuseFirst {
				fx.sc.RunDue(fx.ctx)
				fx.turns.turns()[0].Accept(errors.New("anna has 8 unfinished tasks"))
				wantTurns = 1
			}

			if err := fx.store.DeletePairing(fx.ctx, "anna"); err != nil {
				t.Fatalf("store.DeletePairing() error = %v", err)
			}
			fx.sc.RunDue(fx.ctx)
			fx.sc.RunDue(fx.ctx)

			if got := len(fx.turns.turns()); got != wantTurns {
				t.Fatalf("turns posted after the user lost access = %d, want %d", got, wantTurns)
			}
			got := fx.schedule(t, tt.sched.Name)
			if !strings.Contains(got.LastError, "can no longer call this agent") {
				t.Fatalf("Schedule().LastError = %q, want that the user lost access", got.LastError)
			}
			if tt.wantNextZero && !got.NextRun.IsZero() {
				t.Fatalf("Schedule().NextRun = %v, want none", got.NextRun)
			}
		})
	}
}
