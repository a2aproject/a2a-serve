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

package agentproxy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"golang.org/x/sync/singleflight"

	"github.com/a2aproject/a2a-serve/core/contact"
	"github.com/a2aproject/a2a-serve/internal/a2aproxy"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agenterr"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/approvals"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/nodes"
	"github.com/a2aproject/a2a-serve/internal/auth"
	"github.com/a2aproject/a2a-serve/internal/contacts"
	"github.com/a2aproject/a2a-serve/internal/egressrules"
	"github.com/a2aproject/a2a-serve/internal/gossip"
	"github.com/a2aproject/a2a-serve/internal/mailboxapi"
	"github.com/a2aproject/a2a-serve/internal/network"
	"github.com/a2aproject/a2a-serve/internal/question"
	"github.com/a2aproject/a2a-serve/internal/store"
)

// ContactClients reaches other agents: contacts, through one cached client
// each, agents found on the private network and webhook nodes hosted here.
type ContactClients struct {
	store   *store.Store
	private network.Provider
	nodes   *nodes.Host
	ads     *gossip.Table
	config  func() *agentdir.Config
	// callerKey derives the caller IDs of the calls to other agents.
	callerKey []byte

	// builds joins the concurrent builds of one contact's client, so that
	// two calls don't build one each and destroy the other's.
	builds singleflight.Group
	// discoveries joins concurrent discoveries of the private network.
	discoveries singleflight.Group

	mu       sync.Mutex
	cache    []network.PeerInfo
	cachedAt time.Time
	// rediscovered is when rediscover last bypassed the cache.
	rediscovered time.Time
	// clients are keyed by the lowercase name.
	clients map[string]*contactClient
	// clientUse orders the clients by their last use, for eviction.
	clientUse uint64
	// transports are the transports of the contacts reached directly.
	transports *egressrules.Transports
}

// maxContactClients bounds the cached clients, and the transports of the
// contacts reached directly.
const maxContactClients = 256

// ContactClientsDeps are the dependencies of [ContactClients].
type ContactClientsDeps struct {
	Store   *store.Store
	Private network.Provider
	Nodes   *nodes.Host
	Ads     *gossip.Table
	// Config returns the current config of the agent.
	Config func() *agentdir.Config
	// CallerKey derives the IDs that calls to other agents give the people
	// they are for, so that the agent called keeps them apart. Calls have
	// none without it.
	CallerKey []byte
}

var _ approvals.RemoteAnswerer = (*ContactClients)(nil)

// NewContactClients returns the contact clients of deps.
func NewContactClients(deps ContactClientsDeps) *ContactClients {
	return &ContactClients{
		store:      deps.Store,
		private:    deps.Private,
		nodes:      deps.Nodes,
		ads:        deps.Ads,
		config:     deps.Config,
		callerKey:  deps.CallerKey,
		clients:    map[string]*contactClient{},
		transports: egressrules.NewTransports(maxContactClients),
	}
}

// Contact routes.
const (
	ViaPrivate = contacts.ViaPrivate
	ViaDirect  = contacts.ViaDirect
)

// contactClient is the A2A client of a contact, built for the contact as
// stored when it was made.
type contactClient struct {
	contact store.Contact
	client  *a2aclient.Client
	used    uint64
}

// maxContactResponse limits the size of a response from a contact, and of
// each event of its event streams.
const maxContactResponse = 32 << 20

// Discover lists agents on the private network, cached briefly.
func (cc *ContactClients) Discover(ctx context.Context) ([]network.PeerInfo, error) {
	return cc.discoverWithin(ctx, 30*time.Second)
}

// rediscoverEvery bounds how often [ContactClients.RefreshPeers] bypasses
// the cache of discoveries, so that `a2a-serve peers` stops listing an agent
// soon after it leaves.
const rediscoverEvery = time.Second

// Rediscover lists agents on the private network bypassing the cache,
// unless it did so within minInterval.
func (cc *ContactClients) Rediscover(ctx context.Context, minInterval time.Duration) ([]network.PeerInfo, error) {
	cc.mu.Lock()
	if time.Since(cc.rediscovered) < minInterval {
		cc.mu.Unlock()
		return cc.Discover(ctx)
	}
	cc.rediscovered = time.Now()
	cc.mu.Unlock()
	return cc.discoverWithin(ctx, 0)
}

// discoverWith lists the agents on the private network, cached briefly. When
// found says the cached list lacks what the user asks for, it refreshes the
// list.
func (cc *ContactClients) discoverWith(ctx context.Context, found func([]network.PeerInfo) bool) ([]network.PeerInfo, error) {
	peers, err := cc.Discover(ctx)
	if err != nil || found(peers) {
		return peers, err
	}
	return cc.RefreshPeers(ctx)
}

// RefreshPeers lists the agents on the private network for a user who asks
// for them: it bypasses the cache, unless it did so a moment ago, and
// fetches again the cards of hosts that served none, because an agent may
// have started since.
func (cc *ContactClients) RefreshPeers(ctx context.Context) ([]network.PeerInfo, error) {
	return cc.Rediscover(network.WithRefetchMisses(ctx), rediscoverEvery)
}

func (cc *ContactClients) discoverWithin(ctx context.Context, maxAge time.Duration) ([]network.PeerInfo, error) {
	if cc.private == nil {
		return nil, agenterr.Invalidf("this agent has no private network; add one with `a2a-serve config set --private tailscale` (or a relay URL) and `a2a-serve restart`")
	}
	if err := network.HealthOf(cc.private).Err(); err != nil {
		return nil, err
	}
	if peers, ok := cc.cachedPeers(maxAge); ok {
		return peers, nil
	}
	// The discovery outlives the call that started it, which others may wait for.
	dctx := context.WithoutCancel(ctx)
	ch := cc.discoveries.DoChan("", func() (any, error) { return cc.discover(dctx, maxAge) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.([]network.PeerInfo), nil
	}
}

// discoverTimeout bounds a discovery, which no caller can cancel.
const discoverTimeout = time.Minute

func (cc *ContactClients) cachedPeers(maxAge time.Duration) ([]network.PeerInfo, bool) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	return cc.cache, time.Since(cc.cachedAt) < maxAge
}

func (cc *ContactClients) discover(ctx context.Context, maxAge time.Duration) ([]network.PeerInfo, error) {
	// A discovery that ended since the caller checked the cache filled it.
	if peers, ok := cc.cachedPeers(maxAge); ok {
		return peers, nil
	}
	ctx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()
	peers, err := cc.private.Peers(ctx)
	if err != nil {
		return nil, err
	}
	cc.mu.Lock()
	cc.cache, cc.cachedAt = peers, time.Now()
	cc.mu.Unlock()
	return peers, nil
}

// Locate returns the URL of the contact name, an advertised pairing or an
// agent found by name on the private network, when u is empty, and the
// route to it.
func (cc *ContactClients) Locate(ctx context.Context, name, u string) (string, string, error) {
	if u != "" {
		if cc.private != nil && cc.onPrivateNetwork(ctx, u) {
			return u, ViaPrivate, nil
		}
		return u, ViaDirect, nil
	}
	if _, _, ok := gossip.ParseKey(name); ok {
		u, err := cc.advertisedURL(ctx, name)
		return u, ViaPrivate, err
	}
	peers, err := cc.discoverWith(ctx, func(peers []network.PeerInfo) bool {
		return slices.ContainsFunc(peers, func(p network.PeerInfo) bool { return strings.EqualFold(p.Name, name) })
	})
	if err != nil {
		return "", "", err
	}
	for _, pi := range peers {
		if strings.EqualFold(pi.Name, name) {
			return pi.URL, ViaPrivate, nil
		}
	}
	return "", "", fmt.Errorf("no agent named %q on the private network; pass its URL with --url", name)
}

// advertisedURL returns the URL of a pairing advertised as key, with the
// name `a2a-serve peers` lists it by: the node at its host found on the
// private network. The advertisement only says it exists, so it can't send
// calls outside the private network.
func (cc *ContactClients) advertisedURL(ctx context.Context, key string) (string, error) {
	peers, err := cc.discoverWith(ctx, func(peers []network.PeerInfo) bool {
		return slices.ContainsFunc(cc.ads.List(peers), func(l gossip.Listing) bool {
			return strings.EqualFold(l.Key, key) && l.Agent != nil
		})
	})
	if err != nil {
		return "", err
	}
	for _, l := range cc.ads.List(peers) {
		if !strings.EqualFold(l.Key, key) {
			continue
		}
		if l.Agent == nil {
			return "", fmt.Errorf("%s advertises %s, but isn't on the private network now", l.Host, key)
		}
		return mailboxapi.NodeURL(l.Agent.URL, l.Name), nil
	}
	return "", fmt.Errorf("no agent advertises %s on the private network; `a2a-serve peers` lists the advertised pairings", key)
}

func (cc *ContactClients) onPrivateNetwork(ctx context.Context, u string) bool {
	peers, err := cc.Discover(ctx)
	if err != nil {
		return false
	}
	for _, pi := range peers {
		if strings.TrimSuffix(pi.URL, "/") == strings.TrimSuffix(u, "/") {
			return true
		}
	}
	return false
}

// HTTPClient returns the HTTP client for a contact, which sends its token
// to the contact's host only, limits its responses, and keeps a contact on
// a public URL out of private networks. It has no overall timeout, because
// streams to the contact last as long as its task; callers bound requests
// with their context.
func (cc *ContactClients) HTTPClient(c store.Contact) *http.Client {
	var base *http.Client
	if c.Via == ViaPrivate && cc.private != nil {
		base = cc.private.HTTPClient()
	} else {
		base = &http.Client{Transport: cc.transports.Get(c.URL), CheckRedirect: egressrules.CheckRedirect}
	}
	rt := base.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	limited := &http.Client{Transport: egressrules.LimitResponses(rt, maxContactResponse), CheckRedirect: base.CheckRedirect}
	return contacts.TokenClient(limited, c)
}

// viaAgent returns ctx for calling another agent from a conversation hops
// agents deep, with the caller ID of its user. The agent called caps what
// the call may do by the hop count; the user stays with this server, which
// relays the approvals.
func viaAgent(ctx context.Context, hops int, caller string) context.Context {
	params := a2aclient.ServiceParams{auth.HeaderHops: {strconv.Itoa(hops + 1)}}
	if caller != "" {
		params[auth.HeaderCaller] = []string{caller}
	}
	return a2aclient.AttachServiceParams(ctx, params)
}

// callerID is the opaque, stable ID that calls to the agent name give
// user. Each agent gets other IDs, so that two agents can't tell that one
// person called both. It covers the caller ID of an agent that called this
// one, so that the people behind that agent stay apart too.
func (cc *ContactClients) callerID(name string, user auth.Principal) string {
	if len(cc.callerKey) == 0 || user.ID == "" {
		return ""
	}
	mac := hmac.New(sha256.New, cc.callerKey)
	mac.Write([]byte(strings.ToLower(name) + "\x00" + user.ID + "\x00" + user.Caller))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

// target is an agent the server calls for a user.
type target interface {
	send(ctx context.Context, msg *a2a.Message) (a2a.SendMessageResult, error)
	// stream sends msg and streams the task's events; nil when the agent
	// doesn't stream.
	stream(ctx context.Context, msg *a2a.Message) iter.Seq2[a2a.Event, error]
	// get returns the task with no history, which watches don't read.
	get(ctx context.Context, id a2a.TaskID) (*a2a.Task, error)
	cancel(ctx context.Context, id a2a.TaskID) error
}

type remoteTarget struct {
	c      *a2aclient.Client
	hops   int
	caller string
}

func (t remoteTarget) send(ctx context.Context, msg *a2a.Message) (a2a.SendMessageResult, error) {
	return t.c.SendMessage(viaAgent(ctx, t.hops, t.caller), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
}

func (t remoteTarget) stream(ctx context.Context, msg *a2a.Message) iter.Seq2[a2a.Event, error] {
	// a2a-go falls back to a send that waits for the task without streaming.
	if card := t.c.Card(); card == nil || !card.Capabilities.Streaming {
		return nil
	}
	return t.c.SendStreamingMessage(viaAgent(ctx, t.hops, t.caller), &a2a.SendMessageRequest{Message: msg})
}

func (t remoteTarget) get(ctx context.Context, id a2a.TaskID) (*a2a.Task, error) {
	return t.c.GetTask(viaAgent(ctx, t.hops, t.caller), &a2a.GetTaskRequest{ID: id, HistoryLength: new(int)})
}

func (t remoteTarget) cancel(ctx context.Context, id a2a.TaskID) error {
	_, err := t.c.CancelTask(viaAgent(ctx, t.hops, t.caller), &a2a.CancelTaskRequest{ID: id})
	return err
}

type localTarget struct {
	h a2asrv.RequestHandler
	p auth.Principal
}

func (t localTarget) send(ctx context.Context, msg *a2a.Message) (a2a.SendMessageResult, error) {
	return t.h.SendMessage(auth.InProcess(ctx, t.p), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
}

func (t localTarget) stream(ctx context.Context, msg *a2a.Message) iter.Seq2[a2a.Event, error] {
	return t.h.SendStreamingMessage(auth.InProcess(ctx, t.p), &a2a.SendMessageRequest{Message: msg})
}

func (t localTarget) get(ctx context.Context, id a2a.TaskID) (*a2a.Task, error) {
	return t.h.GetTask(auth.InProcess(ctx, t.p), &a2a.GetTaskRequest{ID: id, HistoryLength: new(int)})
}

func (t localTarget) cancel(ctx context.Context, id a2a.TaskID) error {
	_, err := t.h.CancelTask(auth.InProcess(ctx, t.p), &a2a.CancelTaskRequest{ID: id})
	return err
}

// ErrOffline is returned when a contact can't be reached.
var ErrOffline = errors.New("offline")

// target resolves an agent name to a contact or a hosted node, called for
// user hops agents deep.
func (cc *ContactClients) target(ctx context.Context, name string, user auth.Principal, hops int) (target, error) {
	node, err := cc.isNode(ctx, name)
	if err != nil {
		return nil, err
	}
	if node {
		return localTarget{h: cc.nodes.Handler(name), p: cc.nodeCaller(user, hops)}, nil
	}
	client, err := cc.contactClient(ctx, name)
	if err != nil {
		return nil, err
	}
	return remoteTarget{c: client, hops: hops, caller: cc.callerID(name, user)}, nil
}

// isNode reports whether name is a webhook node hosted here.
func (cc *ContactClients) isNode(ctx context.Context, name string) (bool, error) {
	_, err := cc.store.Node(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// nodeCaller is the principal this agent calls its nodes as, for user hops
// agents deep. Its harness is another agent to the node, so it is capped
// at member; the node admits the agent hosting it explicitly.
func (cc *ContactClients) nodeCaller(user auth.Principal, hops int) auth.Principal {
	return auth.Principal{
		ID: "agent:" + cc.config().Name, Role: auth.RoleMember, OnBehalfOf: user.ID,
		Identity: auth.Identity{Network: network.ListenerHarness, Hops: hops + 1},
	}
}

// callable reports whether name is a contact, a hosted node, or an agent
// on the private network the agent may call.
func (cc *ContactClients) callable(ctx context.Context, name string) (bool, error) {
	if node, err := cc.isNode(ctx, name); err != nil || node {
		return node, err
	}
	_, err := cc.contact(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// CallablePeers returns the names of the agents on the private network the
// agent may call by name: all of them with --private-allow-outgoing
// everyone, and none otherwise.
func (cc *ContactClients) CallablePeers(ctx context.Context) []string {
	if !cc.CallsPeers() {
		return nil
	}
	peers, err := cc.Discover(ctx)
	if err != nil {
		slog.Warn("listing the agents on the private network", "error", err)
		return nil
	}
	names := make([]string, 0, len(peers))
	for _, p := range peers {
		names = append(names, p.Name)
	}
	return names
}

// CallsPeers reports whether the agent may call everyone on its private
// network.
func (cc *ContactClients) CallsPeers() bool {
	return cc.private != nil && cc.config().Policy.PrivateAllowOutgoing == agentdir.AccessEveryone
}

// contact returns the contact name, or, when the agent may call everyone
// on its private network, the agent found there by that name, which the
// network's identity authenticates. It returns [store.ErrNotFound] for
// another name.
func (cc *ContactClients) contact(ctx context.Context, name string) (store.Contact, error) {
	c, err := cc.store.Contact(ctx, name)
	if !errors.Is(err, store.ErrNotFound) || !cc.CallsPeers() {
		return c, err
	}
	peers, derr := cc.Discover(ctx)
	if derr != nil {
		return store.Contact{}, derr
	}
	for _, p := range peers {
		if strings.EqualFold(p.Name, name) {
			return store.Contact{Name: p.Name, URL: p.URL, Via: ViaPrivate}, nil
		}
	}
	return store.Contact{}, err
}

// agentTarget returns the node or the contact name, called for c. A node is
// served in-process, as the principal of its hosting agent.
func (cc *ContactClients) agentTarget(ctx context.Context, c Claims, name string) (contact.Target, error) {
	node, err := cc.isNode(ctx, name)
	if err != nil {
		return contact.Target{}, err
	}
	if node {
		pr := cc.nodeCaller(c.User, c.User.Hops)
		return contact.Local(&a2aproxy.ContextHandler{Handler: cc.nodes.Handler(name), Context: func(ctx context.Context) context.Context {
			return auth.WithPrincipal(ctx, pr)
		}}), nil
	}
	client, err := cc.contactClient(ctx, name)
	if err != nil {
		return contact.Target{}, err
	}
	caller := cc.callerID(name, c.User)
	h := &a2aproxy.ClientHandler{Client: client, Context: func(ctx context.Context) context.Context {
		if caller == "" {
			return ctx
		}
		return a2aclient.AttachServiceParams(ctx, a2aclient.ServiceParams{auth.HeaderCaller: {caller}})
	}}
	return contact.Remote(networkNamed{RequestHandler: h, agent: name}), nil
}

// contactClient returns the client of a contact, or of an agent on the
// private network the agent may call, one per name: the user and hop count
// go with each request. A client is rebuilt when the contact changed, and
// dropped with the contact. It returns [store.ErrNotFound] for a name it
// can't call.
func (cc *ContactClients) contactClient(ctx context.Context, name string) (*a2aclient.Client, error) {
	c, err := cc.contact(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		cc.forgetClient(name)
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if client := cc.cachedClient(name, c); client != nil {
		return client, nil
	}
	// The build outlives the call that started it, which others may wait for.
	bctx := context.WithoutCancel(ctx)
	ch := cc.builds.DoChan(buildKey(c), func() (any, error) { return cc.buildClient(bctx, name, c) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*a2aclient.Client), nil
	}
}

// buildKey identifies a contact as stored, so that a changed contact isn't
// served the client built for its previous version.
func buildKey(c store.Contact) string {
	return strings.Join([]string{c.Name, c.URL, c.Via, c.Token}, "\x00")
}

func (cc *ContactClients) buildClient(ctx context.Context, name string, c store.Contact) (*a2aclient.Client, error) {
	if client := cc.cachedClient(name, c); client != nil {
		return client, nil
	}
	hc := cc.HTTPClient(c)
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	card, err := agentcard.NewResolver(hc).Resolve(cctx, c.URL, agentcard.WithPath(a2asrv.WellKnownAgentCardPath))
	if err != nil {
		return nil, fmt.Errorf("%s is %w (%w)", name, ErrOffline, err)
	}
	client, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(hc), a2aclient.WithRESTTransport(hc))
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", name, err)
	}
	cc.mu.Lock()
	key := strings.ToLower(name)
	dropped := []*contactClient{cc.clients[key]}
	cc.clientUse++
	cc.clients[key] = &contactClient{contact: c, client: client, used: cc.clientUse}
	for len(cc.clients) > maxContactClients {
		dropped = append(dropped, cc.evictClientLocked())
	}
	cc.mu.Unlock()
	for _, old := range dropped {
		if old != nil {
			destroyClient(old.client)
		}
	}
	return client, nil
}

// evictClientLocked drops the least recently used client.
func (cc *ContactClients) evictClientLocked() *contactClient {
	var (
		oldest string
		e      *contactClient
	)
	for k, v := range cc.clients {
		if e == nil || v.used < e.used {
			oldest, e = k, v
		}
	}
	delete(cc.clients, oldest)
	return e
}

func (cc *ContactClients) cachedClient(name string, c store.Contact) *a2aclient.Client {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cached := cc.clients[strings.ToLower(name)]; cached != nil && sameContact(cached.contact, c) {
		cc.clientUse++
		cached.used = cc.clientUse
		return cached.client
	}
	return nil
}

func sameContact(a, b store.Contact) bool {
	return a.URL == b.URL && a.Token == b.Token && a.Via == b.Via
}

// Forget drops the client of a contact and what its transport found about
// its address, so that the owner's change, such as
// moving the contact to a private network, takes effect.
func (cc *ContactClients) Forget(c store.Contact) {
	cc.forgetClient(c.Name)
	cc.transports.Forget(c.URL)
}

func (cc *ContactClients) forgetClient(name string) {
	key := strings.ToLower(name)
	cc.mu.Lock()
	old := cc.clients[key]
	delete(cc.clients, key)
	cc.mu.Unlock()
	if old != nil {
		destroyClient(old.client)
	}
}

// Close drops the clients of all contacts and closes their idle
// connections.
func (cc *ContactClients) Close(context.Context) error {
	cc.mu.Lock()
	clients := cc.clients
	cc.clients = map[string]*contactClient{}
	cc.mu.Unlock()
	for _, c := range clients {
		destroyClient(c.client)
	}
	cc.transports.Close()
	return nil
}

func destroyClient(c *a2aclient.Client) {
	if err := c.Destroy(); err != nil {
		slog.Debug("closing a2a client", "error", err)
	}
}

// answerTimeout bounds forwarding an answer to a remote agent.
const answerTimeout = 30 * time.Second

// AnswerRemote forwards an answer to a remote agent's question.
func (cc *ContactClients) AnswerRemote(ctx context.Context, rec store.Question, q *question.Question, opt question.Option, by auth.Principal) error {
	ctx, cancel := context.WithTimeout(ctx, answerTimeout)
	defer cancel()
	t, err := cc.answerTarget(ctx, rec)
	if err != nil {
		return err
	}
	msg, err := question.AnswerMessage(a2a.TaskID(rec.TaskID), rec.ContextID, q, opt.ID, "")
	if err != nil {
		return err
	}
	if _, err = t.send(ctx, msg); err != nil {
		cc.forgetClient(rec.Contact)
	}
	return err
}

// answerTarget is the agent of a remote question, called for the user its
// task runs for, as the call that started the task did: the agent called
// keeps the task in the agent process of that user, whoever answers.
func (cc *ContactClients) answerTarget(ctx context.Context, rec store.Question) (target, error) {
	user := auth.Principal{ID: rec.User}
	w, err := cc.store.Watch(ctx, rec.Contact, rec.TaskID)
	switch {
	case err == nil:
		user = auth.Principal{ID: w.OnBehalfOf}
		if w.Identity != "" {
			if err := json.Unmarshal([]byte(w.Identity), &user.Identity); err != nil {
				return nil, fmt.Errorf("reading the identity of %s: %w", w.OnBehalfOf, err)
			}
		}
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	return cc.target(ctx, rec.Contact, user, user.Hops)
}

// StreamAnswer sends msg, by's answer to a question of the task of the
// agent rec.Contact, and calls accepted once with the error of the send, as
// soon as the task took it or refused it. Until the agent stops streaming
// the task or ctx ends, it passes the task's further events to progress,
// from another goroutine; an agent that doesn't stream passes none.
func (cc *ContactClients) StreamAnswer(ctx context.Context, rec store.Question, msg *a2a.Message, by auth.Principal, accepted func(error), progress func(a2a.Event)) {
	t, err := cc.answerTarget(ctx, rec)
	if err != nil {
		accepted(err)
		return
	}
	events := t.stream(ctx, msg)
	if events == nil {
		_, err = t.send(ctx, msg)
		if err != nil {
			cc.forgetClient(rec.Contact)
		}
		accepted(err)
		return
	}
	next, stop := iter.Pull2(events)
	ev, err, ok := next()
	if !ok {
		err = fmt.Errorf("%s ended the stream of task %s without an event", rec.Contact, rec.TaskID)
	}
	if err != nil {
		stop()
		cc.forgetClient(rec.Contact)
		accepted(err)
		return
	}
	accepted(nil)
	go func() {
		defer stop()
		for ok && err == nil {
			progress(ev)
			ev, err, ok = next()
		}
		if err != nil && ctx.Err() == nil {
			slog.Info("stopped following an answered task", "agent", rec.Contact, "task", rec.TaskID, "error", err)
		}
	}()
}
