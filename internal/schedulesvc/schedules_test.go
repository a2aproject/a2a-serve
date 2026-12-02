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

package schedulesvc

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/agenterr"
	"github.com/a2aproject/a2a-serve/internal/auth"
	"github.com/a2aproject/a2a-serve/internal/schedule"
	"github.com/a2aproject/a2a-serve/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return s
}

func TestResolveUser(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	if _, err := s.EnsurePairing(context.Background(), store.Pairing{Name: "anna", Kind: "person", Role: auth.RoleMember}); err != nil {
		t.Fatalf("EnsurePairing() error = %v", err)
	}
	tests := []struct {
		who     string
		want    string
		wantErr bool
	}{
		{who: "", want: auth.OwnerID},
		{who: auth.OwnerName, want: auth.OwnerID},
		{who: auth.OwnerID, want: auth.OwnerID},
		{who: auth.LocalPairing, want: auth.OwnerID},
		{who: "pair:local", want: auth.OwnerID},
		{who: "anna", want: "pair:anna"},
		{who: "pair:anna", want: "pair:anna"},
		{who: "nobody", wantErr: true},
		{who: "email:anna@example.com", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.who, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveUser(context.Background(), s, tc.who)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ResolveUser(%q) error = %v, want error %v", tc.who, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("ResolveUser(%q) = %q, want %q", tc.who, got, tc.want)
			}
		})
	}
}

func TestAddScheduleAsLocalRunsAsOwner(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	ctx := context.Background()
	if err := s.PutLink(ctx, store.Link{Messenger: "telegram", Identity: "telegram:1", Pairing: auth.LocalPairing, Conv: "dm1"}, ""); err != nil {
		t.Fatalf("PutLink() error = %v", err)
	}

	got, err := Service{Store: s}.Add(ctx, schedule.Request{Name: "brief", Cron: "@daily", Prompt: "brief me", As: auth.LocalPairing, Chat: "telegram:local"}, auth.Owner(), "")
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}

	want := struct{ User, DeliverUser, DeliverMessenger string }{User: auth.OwnerID, DeliverUser: auth.OwnerID, DeliverMessenger: "telegram"}
	if diff := cmp.Diff(want, struct{ User, DeliverUser, DeliverMessenger string }{got.UserID, got.DeliverUser, got.DeliverMessenger}); diff != "" {
		t.Fatalf("Add() wrong result (-want +got) diff = %s", diff)
	}
}

func TestAddScheduleRecordsGroupChat(t *testing.T) {
	t.Parallel()
	anna := auth.Principal{ID: "pair:anna", Role: auth.RoleMember, Identity: auth.Identity{Pairing: "anna"}}
	tests := []struct {
		name      string
		ctx       context.Context
		contextID string
		want      bool
	}{
		{name: "in a group chat", ctx: auth.InGroupChat(context.Background()), contextID: "ctx1", want: true},
		{name: "in a direct chat", ctx: context.Background(), contextID: "ctx1"},
		{name: "by the owner outside a conversation", ctx: auth.InGroupChat(context.Background())},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			by := anna
			if tc.contextID == "" {
				by = auth.Owner()
			}
			if _, err := (Service{Store: s}).Add(tc.ctx, schedule.Request{Name: "brief", Cron: "@daily", Prompt: "brief me"}, by, tc.contextID); err != nil {
				t.Fatalf("Add() error = %v", err)
			}
			got, err := s.Schedule(context.Background(), "brief")
			if err != nil {
				t.Fatalf("Schedule() error = %v", err)
			}
			if got.GroupChat != tc.want {
				t.Fatalf("Schedule() GroupChat = %v, want %v", got.GroupChat, tc.want)
			}
		})
	}
}

func TestAddScheduleWithinLimits(t *testing.T) {
	t.Parallel()
	limits := Limits{PerUser: 2, MinInterval: 5 * time.Minute}
	tests := []struct {
		name     string
		limits   Limits
		existing int
		req      schedule.Request
		wantErr  string
	}{
		{name: "within the limits", limits: limits, existing: 1, req: schedule.Request{Cron: "*/5 * * * *"}},
		{name: "one-time", limits: limits, existing: 1, req: schedule.Request{At: "2099-01-01 10:00"}},
		{name: "too many", limits: limits, existing: 2, req: schedule.Request{Cron: "@daily"}, wantErr: "at most 2 schedules"},
		{name: "every minute interval", limits: limits, req: schedule.Request{Cron: "@every 1m"}, wantErr: "at least 5 minutes apart"},
		{name: "every minute", limits: limits, req: schedule.Request{Cron: "* * * * *"}, wantErr: "at least 5 minutes apart"},
		{name: "no limits", existing: 2, req: schedule.Request{Cron: "@every 1m"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			ctx := context.Background()
			m := Service{Store: s, Limits: tc.limits}
			for i := range tc.existing {
				if _, err := m.Add(ctx, schedule.Request{Name: fmt.Sprintf("old%d", i), Cron: "@daily", Prompt: "x"}, auth.Owner(), "ctx1"); err != nil {
					t.Fatalf("Add() error = %v", err)
				}
			}
			tc.req.Name, tc.req.Prompt = "new", "x"

			_, err := m.Add(ctx, tc.req, auth.Owner(), "ctx1")

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Add() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !agenterr.IsRequest(err) {
				t.Fatalf("Add() error = %v, want a request error with %q", err, tc.wantErr)
			}
		})
	}
}

func TestResolveUserUnknownHints(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	tests := []struct {
		who  string
		want string
	}{
		{who: "nobody", want: "unknown user nobody: pair them first with `a2a-serve pair invite nobody`"},
		{who: "pair:nobody", want: "unknown user nobody: pair them first with `a2a-serve pair invite nobody`"},
		{who: "email:anna@example.com", want: "unknown user anna@example.com"},
	}
	for _, tc := range tests {
		t.Run(tc.who, func(t *testing.T) {
			t.Parallel()
			_, err := ResolveUser(context.Background(), s, tc.who)
			if got := agenterr.Text(err); got != tc.want {
				t.Fatalf("ResolveUser(%q) error = %q, want %q", tc.who, got, tc.want)
			}
		})
	}
}

func TestAddScheduleChatNeedsTheMessenger(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		has     bool
		chat    string
		wantErr string
	}{
		{name: "missing messenger", chat: "telegram:local", wantErr: "--chat telegram needs the telegram messenger: add it first, see `a2a-serve messenger add telegram --help`"},
		{name: "messenger present", has: true, chat: "telegram:local"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openStore(t)
			ctx := context.Background()
			if err := s.PutLink(ctx, store.Link{Messenger: "telegram", Identity: "telegram:1", Pairing: auth.LocalPairing, Conv: "dm1"}, ""); err != nil {
				t.Fatalf("PutLink() error = %v", err)
			}
			m := Service{Store: s, HasMessenger: func(string) bool { return tc.has }}

			_, err := m.Add(ctx, schedule.Request{Name: "brief", Cron: "@daily", Prompt: "brief me", As: auth.LocalPairing, Chat: tc.chat}, auth.Owner(), "")

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Add() error = %v, want nil", err)
				}
				return
			}
			if got := agenterr.Text(err); got != tc.wantErr || !agenterr.IsRequest(err) {
				t.Fatalf("Add() error = %q, want a request error %q", got, tc.wantErr)
			}
		})
	}
}
