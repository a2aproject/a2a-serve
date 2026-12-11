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

package auth

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/internal/cryptoutil"
	"github.com/a2aproject/a2a-serve/internal/mailboxapi"
	"github.com/a2aproject/a2a-serve/internal/messenger"
	"github.com/a2aproject/a2a-serve/internal/network"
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

type fakeNet struct {
	network.Provider
	name  string
	peers map[string]*network.Peer
	// members are the machines on the network by node; nil for a network
	// that can't look them up.
	members map[string]*network.Peer
}

func (f fakeNet) Name() string { return f.name }

func (f fakeNet) WhoIs(_ context.Context, addr string) (*network.Peer, error) {
	if p, ok := f.peers[addr]; ok {
		return p, nil
	}
	return nil, network.ErrNoIdentity
}

func (f fakeNet) Member(_ context.Context, node string) (*network.Peer, error) {
	if f.members == nil {
		return nil, network.ErrUnsupported
	}
	if p, ok := f.members[node]; ok {
		return p, nil
	}
	return nil, network.ErrNoIdentity
}

func header(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func pair(t *testing.T, s *store.Store, name, role string) {
	t.Helper()
	if _, err := s.EnsurePairing(context.Background(), store.Pairing{Name: name, Role: role}); err != nil {
		t.Fatalf("EnsurePairing(%s) error = %v", name, err)
	}
}

func issueToken(t *testing.T, s *store.Store, name, kind string) string {
	t.Helper()
	tok, _, err := IssueToken(context.Background(), s, name, "https://agent", kind)
	if err != nil {
		t.Fatalf("IssueToken(%s) error = %v", name, err)
	}
	return tok
}

func TestChainAuthenticate(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	ctx := context.Background()
	pair(t, s, "grok", RoleMember)
	code, _, err := MintCode(ctx, s, "grok")
	if err != nil {
		t.Fatalf("MintCode() error = %v", err)
	}
	c, err := s.TakeCode(ctx, NormalizeCode(strings.ToLower(code)), store.AnyCode)
	if err != nil {
		t.Fatalf("TakeCode() error = %v", err)
	}
	token := issueToken(t, s, c.Pairing, "agent")
	pair(t, s, "phone", RoleOwner)
	ownerToken := issueToken(t, s, "phone", "device")
	localToken := issueToken(t, s, LocalPairing, "")
	nodeToken := mailboxapi.NewNodeToken("https://agent/mailbox", "grok-node", "secret")
	if err := s.PutNode(ctx, store.Node{ID: "grok-node", Name: "Grok", TokenHash: cryptoutil.Hash(nodeToken)}); err != nil {
		t.Fatalf("PutNode() error = %v", err)
	}
	googleToken := putGoogleToken(t, s, "anna@example.com", "example.com")

	net := fakeNet{name: network.ProviderTailscale, peers: map[string]*network.Peer{
		"100.1.1.1:5000": {Email: "me@example.com", Node: "nMe", Self: true},
		"100.1.1.2:5000": {Email: "anna@example.com", Node: "nAnna"},
		"100.1.1.3:5000": {Node: "nTagged"},
	}}
	tests := []struct {
		name        string
		policy      Policy
		req         Request
		want        Principal
		wantErr     error
		wantRefused string
	}{
		{
			name:   "tailnet self",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.1:5000", Header: http.Header{}},
			want: Principal{ID: OwnerID, Role: RoleOwner, Identity: Identity{
				Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Email: "me@example.com", EmailSource: EmailFromNetwork, Node: "nMe", Self: true,
			}},
		},
		{
			name:   "tailnet self through another agent",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.1:5000", Header: header(HeaderHops, "1", "X-A2A-Serve-On-Behalf-Of", OwnerID)},
			want: Principal{ID: "email:me@example.com", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Email: "me@example.com", EmailSource: EmailFromNetwork, Node: "nMe", Self: true, Hops: 1,
			}},
		},
		{
			name:   "everyone on the tailnet",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.2:5000", Header: http.Header{}},
			want: Principal{ID: "email:anna@example.com", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Email: "anna@example.com", EmailSource: EmailFromNetwork, Node: "nAnna",
			}},
		},
		{
			name:   "tagged tailnet node",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.3:5000", Header: http.Header{}},
			want: Principal{ID: "node:tailscale:nTagged", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Node: "nTagged",
			}},
		},
		{
			name:        "tailnet user without a pairing when the private network is closed",
			policy:      testPolicy(false, nil),
			req:         Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.2:5000", Header: http.Header{}},
			wantRefused: "anna@example.com on the tailnet",
		},
		{
			name:   "allowed tailnet email when the private network is closed",
			policy: testPolicy(false, []string{"anna@example.com"}),
			req:    Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.2:5000", Header: http.Header{}},
			want: Principal{ID: "email:anna@example.com", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Email: "anna@example.com", EmailSource: EmailFromNetwork, Node: "nAnna",
			}},
		},
		{
			name:        "domain pattern doesn't match a tailnet email",
			policy:      testPolicy(false, []string{"*@example.com"}),
			req:         Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.2:5000", Header: http.Header{}},
			wantRefused: "anna@example.com on the tailnet",
		},
		{
			name:    "network identity ignored on public listener",
			policy:  testPolicy(true, nil),
			req:     Request{Listener: network.ListenerPublic, RemoteAddr: "100.1.1.1:5000", Header: http.Header{}},
			wantErr: ErrNoCredential,
		},
		{
			name:   "anyone on the public listener",
			policy: Policy{Guests: []string{MemberAnyone}},
			req:    Request{Listener: network.ListenerPublic, Header: http.Header{}},
			want:   Principal{ID: GuestID, Role: RoleGuest, Identity: Identity{Network: network.ListenerPublic}},
		},
		{
			name:    "anyone on the local listener",
			policy:  Policy{Guests: []string{MemberAnyone}},
			req:     Request{Listener: network.ListenerLocal, Header: http.Header{}},
			wantErr: ErrNoCredential,
		},
		{
			name:   "pairing token",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+token)},
			want: Principal{ID: "pair:grok", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPublic, Pairing: "grok", PairingRole: RoleMember,
			}},
		},
		{
			name:   "owner pairing token keeps its own principal",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+ownerToken)},
			want: Principal{ID: "pair:phone", Role: RoleOwner, Identity: Identity{
				Network: network.ListenerPublic, Pairing: "phone", PairingRole: RoleOwner,
			}},
		},
		{
			name:   "owner pairing token through another agent",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+ownerToken, HeaderHops, "2")},
			want: Principal{ID: "pair:phone", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPublic, Pairing: "phone", PairingRole: RoleOwner, Hops: 2,
			}},
		},
		{
			name:   "agent names the person behind its call",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+ownerToken, HeaderHops, "1", HeaderCaller, "Zm9vYmFy_-09")},
			want: Principal{ID: "pair:phone", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPublic, Pairing: "phone", PairingRole: RoleOwner, Hops: 1, Caller: "Zm9vYmFy_-09",
			}},
		},
		{
			name:   "caller without hops ignored",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+ownerToken, HeaderCaller, "Zm9vYmFy")},
			want: Principal{ID: "pair:phone", Role: RoleOwner, Identity: Identity{
				Network: network.ListenerPublic, Pairing: "phone", PairingRole: RoleOwner,
			}},
		},
		{
			name:   "caller with other characters ignored",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+ownerToken, HeaderHops, "1", HeaderCaller, "../anna")},
			want: Principal{ID: "pair:phone", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPublic, Pairing: "phone", PairingRole: RoleOwner, Hops: 1,
			}},
		},
		{
			name:   "too long caller ignored",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+ownerToken, HeaderHops, "1", HeaderCaller, strings.Repeat("a", 65))},
			want: Principal{ID: "pair:phone", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPublic, Pairing: "phone", PairingRole: RoleOwner, Hops: 1,
			}},
		},
		{
			name:   "pairing token on the tailnet takes the higher role",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.2:5000", Header: header("Authorization", "Bearer "+ownerToken)},
			want: Principal{ID: "pair:phone", Role: RoleOwner, Identity: Identity{
				Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Email: "anna@example.com", EmailSource: EmailFromNetwork, Node: "nAnna",
				Pairing: "phone", PairingRole: RoleOwner,
			}},
		},
		{
			name:   "negative hops ignored",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+ownerToken, HeaderHops, "-1000")},
			want: Principal{ID: "pair:phone", Role: RoleOwner, Identity: Identity{
				Network: network.ListenerPublic, Pairing: "phone", PairingRole: RoleOwner,
			}},
		},
		{
			name:   "local token on the local listener",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerLocal, Header: header("Authorization", "Bearer "+localToken)},
			want:   Principal{ID: OwnerID, Role: RoleOwner, Identity: Identity{Network: network.ListenerLocal, Self: true}},
		},
		{
			name:    "local token on the public listener",
			policy:  testPolicy(true, nil),
			req:     Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+localToken)},
			wantErr: ErrNoCredential,
		},
		{
			name:        "local token on the private listener",
			policy:      testPolicy(false, nil),
			req:         Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.3:5000", Header: header("Authorization", "Bearer "+localToken)},
			wantRefused: "the machine nTagged on the tailnet",
		},
		{
			name:    "unknown token",
			policy:  testPolicy(true, nil),
			req:     Request{Listener: network.ListenerLocal, Header: http.Header{"Authorization": {"Bearer a2p_nope"}}},
			wantErr: ErrNoCredential,
		},
		{
			name:   "allowed Google sign-in",
			policy: testPolicy(true, []string{"*@example.com"}),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+googleToken)},
			want: Principal{ID: "email:anna@example.com", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPublic, Email: "anna@example.com", EmailSource: EmailFromGoogle, Domain: "example.com",
			}},
		},
		{
			name:        "Google sign-in no longer allowed",
			policy:      testPolicy(true, []string{"bob@example.com"}),
			req:         Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+googleToken)},
			wantRefused: "anna@example.com with Google sign-in",
		},
		{
			name:   "node token",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+nodeToken, HeaderHops, "1")},
			want: Principal{ID: "node:grok-node", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPublic, WebhookNode: "grok-node", Hops: 1,
			}},
		},
		{
			name:    "node token with a wrong secret",
			policy:  testPolicy(true, nil),
			req:     Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+mailboxapi.NewNodeToken("https://agent/mailbox", "grok-node", "stale"))},
			wantErr: ErrUnknownToken,
		},
		{
			name:    "revoked pairing token",
			policy:  testPolicy(true, nil),
			req:     Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+TokenPrefix+"revoked")},
			wantErr: ErrUnknownToken,
		},
		{
			name:    "token of an unknown node",
			policy:  testPolicy(true, nil),
			req:     Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+mailboxapi.NewNodeToken("https://agent/mailbox", "nobody", "secret"))},
			wantErr: ErrUnknownToken,
		},
		{
			name:    "revoked pairing token when anyone may call",
			policy:  Policy{Guests: []string{MemberAnyone}},
			req:     Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+TokenPrefix+"revoked")},
			wantErr: ErrUnknownToken,
		},
		{
			name:    "unknown token when anyone may call",
			policy:  Policy{Guests: []string{MemberAnyone}},
			req:     Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer nope")},
			wantErr: ErrUnknownToken,
		},
		{
			name:    "local token on the public listener when anyone may call",
			policy:  Policy{Guests: []string{MemberAnyone}},
			req:     Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+localToken)},
			wantErr: ErrUnknownToken,
		},
		{
			name:   "Google sign-in of an email the owner doesn't allow when anyone may call",
			policy: Policy{Guests: []string{MemberAnyone}},
			req:    Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+googleToken)},
			want: Principal{ID: "email:anna@example.com", Role: RoleGuest, Identity: Identity{
				Network: network.ListenerPublic, Email: "anna@example.com", EmailSource: EmailFromGoogle, Domain: "example.com",
			}},
		},
		{
			name:   "tailnet user with a revoked token",
			policy: testPolicy(true, nil),
			req:    Request{Listener: network.ListenerPrivate, RemoteAddr: "100.1.1.2:5000", Header: header("Authorization", "Bearer "+TokenPrefix+"revoked")},
			want: Principal{ID: "email:anna@example.com", Role: RoleMember, Identity: Identity{
				Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Email: "anna@example.com", EmailSource: EmailFromNetwork, Node: "nAnna",
			}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chain := &Chain{Store: s, Net: net, Policy: func() Policy { return tc.policy }}
			got, err := chain.Authenticate(ctx, tc.req)
			if tc.wantRefused != "" {
				var refused *RefusedError
				if !errors.As(err, &refused) {
					t.Fatalf("Authenticate() error = %v, want a refusal", err)
				}
				if d := refused.Identity.Describe(); d != tc.wantRefused {
					t.Fatalf("Authenticate() refused %q, want %q", d, tc.wantRefused)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Authenticate() error = %v, want %v", err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("Authenticate() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func putGoogleToken(t *testing.T, s *store.Store, email, domain string) string {
	t.Helper()
	tok := NewToken()
	if err := s.PutToken(context.Background(), tok, store.Token{Email: email, Domain: domain}, ""); err != nil {
		t.Fatalf("PutToken() error = %v", err)
	}
	return tok
}

func TestChainAuthenticateMessenger(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	ctx := context.Background()
	link := func(identity, name, role string) {
		pair(t, s, name, role)
		if err := s.PutLink(ctx, store.Link{Messenger: "telegram", Identity: identity, Pairing: name}, "person"); err != nil {
			t.Fatalf("PutLink() error = %v", err)
		}
	}
	link("telegram:1", LocalPairing, RoleOwner)
	link("telegram:2", "anna", RoleMember)
	link("telegram:3", "phone", RoleOwner)

	tests := []struct {
		name        string
		policy      Policy
		in          messenger.Inbound
		want        Principal
		wantErr     error
		wantRefused string
	}{
		{
			name:   "owner link",
			policy: testPolicy(true, nil),
			in:     messenger.Inbound{Messenger: "telegram", Identity: "telegram:1", Direct: true, Authentic: true},
			want: Principal{ID: OwnerID, Role: RoleOwner, Identity: Identity{
				Network: NetworkChat, Provider: "telegram", ChatAccount: "telegram:1", Direct: true, Self: true,
			}},
		},
		{
			name:   "linked pairing",
			policy: testPolicy(true, nil),
			in:     messenger.Inbound{Messenger: "telegram", Identity: "telegram:2", Authentic: true},
			want: Principal{ID: "pair:anna", Role: RoleMember, Identity: Identity{
				Network: NetworkChat, Provider: "telegram", ChatAccount: "telegram:2", Pairing: "anna", PairingRole: RoleMember,
			}},
		},
		{
			name:   "linked owner pairing",
			policy: testPolicy(true, nil),
			in:     messenger.Inbound{Messenger: "telegram", Identity: "telegram:3", Authentic: true},
			want: Principal{ID: "pair:phone", Role: RoleOwner, Identity: Identity{
				Network: NetworkChat, Provider: "telegram", ChatAccount: "telegram:3", Pairing: "phone", PairingRole: RoleOwner,
			}},
		},
		{
			name:        "unlinked account",
			policy:      testPolicy(true, nil),
			in:          messenger.Inbound{Messenger: "telegram", Identity: "telegram:4", Direct: true, Authentic: true},
			wantRefused: "telegram:4 on telegram",
		},
		{
			name:   "allowed email sender that passed DMARC",
			policy: testPolicy(true, []string{"*@example.com"}),
			in:     messenger.Inbound{Messenger: "email", Identity: "anna@example.com", Direct: true, Authentic: true},
			want: Principal{ID: "email:anna@example.com", Role: RoleMember, Identity: Identity{
				Network: NetworkChat, Provider: "email", ChatAccount: "anna@example.com", Direct: true,
				Email: "anna@example.com", EmailSource: EmailFromMail, Domain: "example.com",
			}},
		},
		{
			name:        "email sender not allowed",
			policy:      testPolicy(true, []string{"bob@example.com"}),
			in:          messenger.Inbound{Messenger: "email", Identity: "anna@example.com", Direct: true, Authentic: true},
			wantRefused: "anna@example.com by email",
		},
		{
			name:    "unverified sender",
			policy:  testPolicy(true, []string{"anna@example.com"}),
			in:      messenger.Inbound{Messenger: "email", Identity: "anna@example.com", Direct: true},
			wantErr: ErrNoCredential,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chain := &Chain{Store: s, Policy: func() Policy { return tc.policy }}
			got, err := chain.Authenticate(ctx, Request{Messenger: &tc.in})
			if tc.wantRefused != "" {
				var refused *RefusedError
				if !errors.As(err, &refused) {
					t.Fatalf("Authenticate() error = %v, want a refusal", err)
				}
				if d := refused.Identity.Describe(); d != tc.wantRefused {
					t.Fatalf("Authenticate() refused %q, want %q", d, tc.wantRefused)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Authenticate() error = %v, want %v", err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("Authenticate() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestChainRefresh(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	ctx := context.Background()
	pair(t, s, "phone", RoleMember)
	issueToken(t, s, "phone", "device")
	if err := s.UpdatePairing(ctx, store.Pairing{Name: "phone", Kind: "device", Role: RoleOwner}); err != nil {
		t.Fatalf("UpdatePairing() error = %v", err)
	}
	if err := s.PutNode(ctx, store.Node{ID: "grok", Name: "grok", Webhook: "https://example.com/hook", Secret: "s"}); err != nil {
		t.Fatalf("PutNode() error = %v", err)
	}
	tailnet := Identity{Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Email: "anna@example.com", EmailSource: EmailFromNetwork, Node: "n1"}
	ownerDevice := Identity{Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Email: "me@example.com", EmailSource: EmailFromNetwork, Node: "n2", Self: true}
	relay := Identity{Network: network.ListenerPrivate, Provider: network.ProviderAgentMesh, Email: "anna@example.com", EmailSource: EmailFromNetwork, Node: "p1"}
	onTailnet := fakeNet{name: network.ProviderTailscale, members: map[string]*network.Peer{"n1": {Email: "anna@example.com", Node: "n1"}}}
	leftTailnet := fakeNet{name: network.ProviderTailscale, members: map[string]*network.Peer{}}

	tests := []struct {
		name        string
		policy      Policy
		net         network.Provider
		id          string
		identity    Identity
		want        Principal
		wantErr     error
		wantRefused bool
	}{
		{
			name:   "you",
			policy: testPolicy(true, nil),
			id:     OwnerID,
			want:   Principal{ID: OwnerID, Role: RoleOwner, Identity: Identity{Self: true}},
		},
		{
			name:   "pairing with its current role",
			policy: testPolicy(true, nil),
			id:     "pair:phone",
			want:   Principal{ID: "pair:phone", Role: RoleOwner, Identity: Identity{Pairing: "phone", PairingRole: RoleOwner}},
		},
		{
			name:    "removed pairing",
			policy:  testPolicy(true, nil),
			id:      "pair:gone",
			wantErr: ErrNoCredential,
		},
		{
			name:   "webhook node",
			policy: testPolicy(true, nil),
			id:     "node:grok",
			want:   Principal{ID: "node:grok", Role: RoleMember, Identity: Identity{WebhookNode: "grok"}},
		},
		{
			name:    "removed webhook node",
			policy:  testPolicy(true, nil),
			id:      "node:gone",
			wantErr: ErrNoCredential,
		},
		{
			name:     "tailnet user while the private network is open",
			policy:   testPolicy(true, nil),
			net:      onTailnet,
			id:       "email:anna@example.com",
			identity: tailnet,
			want:     Principal{ID: "email:anna@example.com", Role: RoleMember, Identity: tailnet},
		},
		{
			name:        "tailnet user once the private network is closed",
			policy:      testPolicy(false, nil),
			net:         onTailnet,
			id:          "email:anna@example.com",
			identity:    tailnet,
			wantRefused: true,
		},
		{
			name:     "tailnet user who left the tailnet",
			policy:   testPolicy(true, nil),
			net:      leftTailnet,
			id:       "email:anna@example.com",
			identity: tailnet,
			wantErr:  ErrNoCredential,
		},
		{
			name:     "tailnet user once the agent left the tailnet",
			policy:   testPolicy(true, nil),
			id:       "email:anna@example.com",
			identity: tailnet,
			wantErr:  ErrNoCredential,
		},
		{
			name:     "tailnet user allowed by email who left the tailnet",
			policy:   testPolicy(false, []string{"anna@example.com"}),
			net:      leftTailnet,
			id:       "email:anna@example.com",
			identity: tailnet,
			wantErr:  ErrNoCredential,
		},
		{
			name:     "your device that left the tailnet",
			policy:   testPolicy(true, nil),
			net:      leftTailnet,
			id:       OwnerID,
			identity: ownerDevice,
			want:     Principal{ID: OwnerID, Role: RoleOwner, Identity: Identity{Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Self: true}},
		},
		{
			name:     "relay user on a relay that can't look up its members",
			policy:   testPolicy(true, nil),
			net:      fakeNet{name: network.ProviderAgentMesh},
			id:       "email:anna@example.com",
			identity: relay,
			want:     Principal{ID: "email:anna@example.com", Role: RoleMember, Identity: relay},
		},
		{
			name:     "relay user once the agent moved to the tailnet",
			policy:   testPolicy(true, nil),
			net:      onTailnet,
			id:       "email:anna@example.com",
			identity: relay,
			wantErr:  ErrNoCredential,
		},
		{
			name:   "machine that left the tailnet",
			policy: testPolicy(true, nil),
			net:    leftTailnet,
			id:     "node:tailscale:n3",
			identity: Identity{
				Network: network.ListenerPrivate, Provider: network.ProviderTailscale, Node: "n3",
			},
			wantErr: ErrNoCredential,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chain := &Chain{Store: s, Net: tc.net, Policy: func() Policy { return tc.policy }}
			got, err := chain.Refresh(ctx, tc.id, tc.identity)
			if tc.wantRefused {
				var refused *RefusedError
				if !errors.As(err, &refused) {
					t.Fatalf("Refresh() error = %v, want a refusal", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Refresh() error = %v, want %v", err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Fatalf("Refresh() wrong result (-want +got) diff = %s", diff)
			}
		})
	}
}

func TestRoleChangeAppliesToNextRequest(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	ctx := context.Background()
	chain := &Chain{Store: s, Policy: func() Policy { return testPolicy(false, nil) }}
	in := &messenger.Inbound{Messenger: "telegram", Identity: "telegram:42", Conv: "42", Direct: true, Authentic: true}
	pair(t, s, "phone", RoleMember)
	if err := s.PutLink(ctx, store.Link{Messenger: in.Messenger, Identity: in.Identity, Pairing: "phone"}, "person"); err != nil {
		t.Fatalf("PutLink() error = %v", err)
	}
	tok := issueToken(t, s, "phone", "device")
	byToken := Request{Listener: network.ListenerPublic, Header: header("Authorization", "Bearer "+tok)}

	if err := s.UpdatePairing(ctx, store.Pairing{Name: "phone", Kind: "person", Role: RoleOwner}); err != nil {
		t.Fatalf("UpdatePairing() error = %v", err)
	}
	for _, r := range []Request{{Messenger: in}, byToken} {
		got, err := chain.Authenticate(ctx, r)
		if err != nil || got.Role != RoleOwner {
			t.Fatalf("Authenticate() after the role change = %+v, %v, want owner", got, err)
		}
	}

	if err := s.DeletePairing(ctx, "phone"); err != nil {
		t.Fatalf("DeletePairing() error = %v", err)
	}
	var refused *RefusedError
	if _, err := chain.Authenticate(ctx, Request{Messenger: in}); !errors.As(err, &refused) {
		t.Fatalf("Authenticate() of a chat link after DeletePairing() error = %v, want a refusal", err)
	}
	if _, err := chain.Authenticate(ctx, byToken); !errors.Is(err, ErrNoCredential) {
		t.Fatalf("Authenticate() of a token after DeletePairing() error = %v, want %v", err, ErrNoCredential)
	}
}

func TestMintSoleCodeRevokesPendingCode(t *testing.T) {
	t.Parallel()
	s, ctx := openStore(t), context.Background()
	first, _, err := MintSoleCode(ctx, s, LocalPairing)
	if err != nil {
		t.Fatalf("MintSoleCode() error = %v", err)
	}
	second, _, err := MintSoleCode(ctx, s, LocalPairing)
	if err != nil {
		t.Fatalf("MintSoleCode() error = %v", err)
	}

	if _, err := s.TakeCode(ctx, NormalizeCode(first), store.AnyCode); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("TakeCode(first) error = %v, want %v", err, store.ErrNotFound)
	}
	if _, err := s.TakeCode(ctx, NormalizeCode(second), store.AnyCode); err != nil {
		t.Fatalf("TakeCode(second) error = %v, want nil", err)
	}
}

func TestDisplayPrincipal(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]string{"": "A caller", "pair:anna": "anna", "owner": "owner"} {
		if got := DisplayPrincipal(id); got != want {
			t.Fatalf("DisplayPrincipal(%q) = %q, want %q", id, got, want)
		}
	}
}
