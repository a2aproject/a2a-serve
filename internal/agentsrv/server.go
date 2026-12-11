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

// Package agentsrv is the server behind `a2a-serve`: one coding agent
// per process, started from its project directory, reachable over A2A on
// localhost, a private network and the internet, and from messengers.
package agentsrv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/a2aproject/a2a-serve/core/a2aserve"
	"github.com/a2aproject/a2a-serve/core/egress"
	"github.com/a2aproject/a2a-serve/internal/a2aerr"
	"github.com/a2aproject/a2a-serve/internal/a2alimit"
	"github.com/a2aproject/a2a-serve/internal/access"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agenterr"
	"github.com/a2aproject/a2a-serve/internal/agentops"
	"github.com/a2aproject/a2a-serve/internal/agentprofile"
	"github.com/a2aproject/a2a-serve/internal/agentrun"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/agentproxy"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/approvals"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/chat"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/inspector"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/nodes"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/oauth"
	"github.com/a2aproject/a2a-serve/internal/agentsrv/schedules"
	"github.com/a2aproject/a2a-serve/internal/auth"
	"github.com/a2aproject/a2a-serve/internal/backup"
	"github.com/a2aproject/a2a-serve/internal/contacts"
	"github.com/a2aproject/a2a-serve/internal/credstore"
	"github.com/a2aproject/a2a-serve/internal/freeport"
	"github.com/a2aproject/a2a-serve/internal/fsutil"
	"github.com/a2aproject/a2a-serve/internal/googleauth"
	"github.com/a2aproject/a2a-serve/internal/gossip"
	"github.com/a2aproject/a2a-serve/internal/httpserver"
	"github.com/a2aproject/a2a-serve/internal/messenger"
	"github.com/a2aproject/a2a-serve/internal/netinstall"
	"github.com/a2aproject/a2a-serve/internal/network"
	"github.com/a2aproject/a2a-serve/internal/pairings"
	"github.com/a2aproject/a2a-serve/internal/store"
	"github.com/a2aproject/a2a-serve/internal/turncount"
	"github.com/a2aproject/a2a-serve/internal/workspaces"
)

// Options configure [Run].
type Options struct {
	// GoogleEndpoints replace Google's OAuth endpoints, for tests.
	GoogleEndpoints *googleauth.Endpoints
	// SharedGoogleClientID is the client ID of the shared Google app whose
	// ID tokens the token exchange accepts; empty turns the exchange off.
	SharedGoogleClientID string
	Dir                  agentdir.Dir
	Config               *agentdir.Config
	Secrets              agentdir.Secrets
	// Out receives progress lines for the user.
	Out io.Writer
	// HarnessLog receives the harness's stderr. Discarded if nil.
	HarnessLog io.Writer
	// ImageProgress receives the output of pulling or building the harness
	// image. HarnessLog if nil.
	ImageProgress io.Writer
	// Executor replaces the ACP executor, for tests.
	Executor a2asrv.AgentExecutor
	// Messengers replace the messengers from the config, for tests.
	Messengers []messenger.Messenger
	// Credentials, if set, receive an owner token for the local URL, so the
	// user running the server can call it from this machine.
	Credentials *credstore.Store
	// TelegramServerURL overrides the Telegram Bot API URL, for tests.
	TelegramServerURL string
	// SetupProblems, if set, returns the problems of this machine's setup
	// to print on start, such as an a2a CLI without the credential helper.
	SetupProblems func(context.Context) []string
	// Ready is called with the server once it serves requests.
	Ready func(*Server)
	// Private and Public replace the networks of the config, for tests.
	Private network.Provider
	Public  network.Provider
	// ResolveNetwork and NewNetwork replace how the server finds the
	// network provider of a network URL and starts it, for tests.
	ResolveNetwork func(ctx context.Context, spec string) (netinstall.Provider, error)
	NewNetwork     func(network.ExternalConfig) (network.Provider, error)
	// Now replaces time.Now for schedules and the backoff of pairing codes,
	// for tests.
	Now func() time.Time
	// Timings replace the delays and timeouts of the server, for tests.
	Timings Timings
	// MaxAgentMessage replaces the 64 MiB limit of a message from the
	// agent, for tests.
	MaxAgentMessage int
}

// Server is a running server.
type Server struct {
	dir     agentdir.Dir
	out     io.Writer
	started time.Time
	cancel  context.CancelFunc

	// rt is the config and secrets the server runs with.
	rt *agentdir.Runtime

	store   *store.Store
	tasks   *store.TaskStore
	handler a2asrv.RequestHandler
	sender  *handlerSender
	chain   *auth.Chain
	bus     *chat.Bus

	// roleRequests are the shares of each listener kind's requests that
	// authenticated members and guests may hold.
	roleRequests map[string]*httpserver.Shares

	private        network.Provider
	public         network.Provider
	resolveNetwork func(ctx context.Context, spec string) (netinstall.Provider, error)
	newNetwork     func(network.ExternalConfig) (network.Provider, error)
	// agent runs the agent processes, the owner's and those of callers, and
	// engine is its engine, for what only the server needs. boundary is the
	// egress boundary of the agent's containers.
	agent    *a2aserve.Agent
	engine   *agentrun.Runner
	boundary *egress.Boundary
	// copies are the private workspaces of the agent processes.
	copies *workspaces.Copies
	// agentRoutes serve the agents URLs to the agent processes, once
	// agentRoutesReady is closed.
	agentRoutes      http.Handler
	agentRoutesReady chan struct{}
	// fatal gets the errors that stop the server.
	fatal chan error
	// callers checks the requests of callers, once the handler is built.
	callers *callerInterceptor
	// pins are the agent directory, .a2a, state and the homes as the server
	// first saw them, which containers of agent processes are checked against.
	pins *agentprofile.Pins
	// existed is set when the agent's database existed before this start,
	// for an agent created by an earlier version.
	existed bool

	credentials       *credstore.Store
	setupProblems     func(context.Context) []string
	telegramServerURL string

	urlMu      sync.Mutex
	localURL   string
	privateURL string
	publicURL  string

	supervisor    *chat.MessengerSupervisor
	chatApprovals *chat.ChatApprovals
	chatTurns     *chat.ChatTurns
	claims        *CallClaims
	clients       *agentproxy.ContactClients
	contacts      contacts.Service
	// peerCards are the cards of the agents on the private network, and
	// cardRefreshChanged starts the wait for the next refresh of the cards
	// over when --contact-refresh changes.
	peerCards          *peerCards
	cardRefreshChanged chan struct{}
	watches            *agentproxy.Watches
	proxy              *agentproxy.HarnessProxy
	relayed            *relayEvents
	schedules          *schedules.Runner
	nodes              *nodes.Host
	pairings           *pairings.Service
	ops                *agentops.Service
	approvals          *approvals.Service
	oauth              *oauth.Server
	// ads are the advertised pairings of the private network.
	ads       *gossip.Table
	backups   backups
	inspector *inspector.Inspector
	// budget limits the tasks of guests.
	budget *guestBudget
	// notes are the notes on tool calls for the results of tasks.
	notes *agentrun.Notes
	// voice transcribes recordings and speaks replies; nil without a
	// speech service.
	voice *voiceTurns
	// queued are the new tasks that wait for their turn in a conversation.
	queued *queuedTurns
	// decider answers tool permissions by the preferences and grants of
	// people.
	decider *toolDecider
	// prefs are the tool calls people allowed in all their conversations.
	prefs *approvals.Preferences
	// allowed answers the approvals that new preferences and grants decide.
	allowed *allowedAnswers
	// sessions are the ACP sessions of the conversations in the current
	// workspace. The agent keys of conversations come from all sessions.
	sessions store.SessionStore
	// unattended are the contexts of turns posted with no conversation,
	// whose tasks nobody watches.
	unattended *chat.ContextSet
	// ends does what follows the end of a task's execution.
	ends *taskEnds
	// sandboxes tell what the container of each agent key gets.
	sandboxes *sandboxes
	// background runs the server's loops, which Run waits for.
	background sync.WaitGroup
	// turns counts the executions of the A2A handler, until a2a-go consumed
	// their last events.
	turns turncount.Count

	// instructionsMu serializes writes of the harness instruction files of
	// each home, and guards storageNotes, the note on the storage of each
	// agent home, and the generations of the instructions: the last one
	// started, and the one written into each home.
	instructionsMu      sync.Mutex
	storageNotes        map[string]string
	instructionsGen     uint64
	instructionsWritten map[string]uint64
	timings             Timings
	// lockFile is the lock file of the state directory the server opened.
	lockFile os.FileInfo
}

// maxExecutions bounds the tasks running at once, and
// maxCallerExecutions those of one caller other than an owner.
const (
	maxExecutions       = 64
	maxCallerExecutions = 8
)

var errCallerBusy = fmt.Errorf("you have %d unfinished tasks; answer or cancel one, or try again later", maxCallerExecutions)

// maxExecutionsOf is the execution limit of a scope, which only callers
// other than owners get.
func maxExecutionsOf(string) int { return maxCallerExecutions }

// closeTimeout bounds closing everything when the server stops. It leaves
// room for the streams of stopped turns to deliver their final events.
const closeTimeout = 30 * time.Second

// stack holds what to close when the server stops, closed in reverse order
// of opening. Only Run owns one.
type stack []func(context.Context) error

func (st *stack) push(f func(context.Context) error) { *st = append(*st, f) }

func (st stack) close() {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	for i := len(st) - 1; i >= 0; i-- {
		if err := st[i](ctx); err != nil {
			slog.Warn("shutdown", "error", err)
		}
	}
}

// Run starts the server and serves until ctx ends or the server is
// stopped through its control socket. It opens the agent's state, builds
// the components, then serves; on the way out, background work stops first
// and everything opened is closed in reverse order.
func Run(ctx context.Context, opts Options) error {
	ctx, cancel := context.WithCancel(ctx)
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{
		dir:     opts.Dir,
		rt:      agentdir.NewRuntime(opts.Dir, opts.Config, opts.Secrets),
		out:     opts.Out,
		started: time.Now(),
		cancel:  cancel,
		bus:     chat.NewBus(),

		credentials:       opts.Credentials,
		telegramServerURL: opts.TelegramServerURL,
		setupProblems:     opts.SetupProblems,
		private:           opts.Private,
		public:            opts.Public,
		resolveNetwork:    opts.ResolveNetwork,
		newNetwork:        opts.NewNetwork,

		timings: opts.Timings.withDefaults(),

		peerCards:          newPeerCards(),
		cardRefreshChanged: make(chan struct{}, 1),
		agentRoutesReady:   make(chan struct{}),
		fatal:              make(chan error, 1),
	}
	if _, err := os.Stat(s.dir.DBPath()); err == nil {
		s.existed = true
	}
	var closers stack
	defer func() {
		cancel()
		closers.close()
	}()
	if err := s.open(ctx, &closers, opts); err != nil {
		return startupError(ctx, err)
	}
	if err := s.build(ctx, &closers, opts); err != nil {
		return startupError(ctx, err)
	}
	chans := opts.Messengers
	if chans == nil {
		var err error
		if chans, err = s.buildMessengers(); err != nil {
			return err
		}
	}
	errc, err := s.serve(ctx, &closers, chans)
	if err != nil {
		return startupError(ctx, err)
	}
	if opts.Ready != nil {
		opts.Ready(s)
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-errc:
		return err
	}
}

// startupError is the error a startup step failed with, or nil when a
// signal or a stop through the control socket ended ctx: then the step may
// fail with an error that doesn't wrap the cancellation, as a killed image
// pull does, and a service manager would restart a server that exits with it.
func startupError(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	slog.Debug("startup interrupted", "error", err)
	return nil
}

// open locks the agent directory and opens its database and the network
// providers.
func (s *Server) open(ctx context.Context, closers *stack, opts Options) error {
	if err := s.dir.Init(); err != nil {
		return err
	}
	release, err := s.dir.LockWithin(agentdir.ProbeWait)
	if errors.Is(err, fsutil.ErrLocked) {
		return s.dir.AlreadyRunning()
	}
	if err != nil {
		return fmt.Errorf("locking the agent directory: %w", err)
	}
	closers.push(func(context.Context) error { return release() })
	if s.lockFile, err = os.Stat(s.dir.LockPath()); err != nil {
		return err
	}
	// Written before the slow startup steps, so that a stop can signal a
	// server whose control socket doesn't exist yet.
	if err := fsutil.WriteAtomic(s.dir.PIDPath(), []byte(strconv.Itoa(pid())), 0o600); err != nil {
		return fmt.Errorf("writing the pid file: %w", err)
	}
	closers.push(func(context.Context) error { return removeIfExists(s.dir.PIDPath()) })
	// An interrupted restore can leave the agent's secrets in plaintext
	// next to .a2a, where the sandbox and git would see them.
	if err := backup.RemoveLeftoverRestores(s.dir); err != nil {
		s.logf("! removing what an interrupted restore left: %v", err)
	}
	if s.pins, err = agentprofile.NewPins(s.dir.Root, s.dir.Path(), s.dir.StateDir(), s.dir.HomeDir()); err != nil {
		return err
	}
	st, err := store.Open(s.dir.DBPath())
	if err != nil {
		return err
	}
	closers.push(func(context.Context) error { return st.Close() })
	s.store = st
	st.SetTaskTTL(s.rt.Config().TaskTTLDuration())
	s.tasks = st.Tasks("", s.viewer)
	n, err := s.tasks.FailUnfinished(ctx, "The server restarted before this task finished. Send the message again.", asksCallerQuestion)
	if err != nil {
		return err
	}
	if n > 0 {
		slog.Info("failed tasks interrupted by the previous run", "count", n)
	}
	if err := s.setupNetwork(ctx, closers); err != nil {
		return err
	}
	if err := s.joinNetwork(ctx); err != nil {
		return err
	}
	s.sessions = s.store.Sessions().In(s.workspace)
	s.copies = workspaces.NewCopies(s.dir.WorkspacesDir())
	return nil
}

// build creates the components and starts the harness. Nothing serves yet.
// Each component gets the ones it uses, so they are created in dependency
// order. The agent's handler runs the approvals, chat turns and watches,
// which send it turns, so [bindHandler] builds them together.
func (s *Server) build(ctx context.Context, closers *stack, opts Options) error {
	ads, err := gossip.Open(filepath.Join(s.dir.StateDir(), "ads.json"), s.rt.Config().Name)
	if err != nil {
		return err
	}
	closers.push(func(context.Context) error { return ads.Close() })
	s.ads = ads
	s.chain = &auth.Chain{Store: s.store, Net: s.private, Policy: s.policy}
	s.roleRequests = map[string]*httpserver.Shares{}
	for _, kind := range []string{network.ListenerLocal, network.ListenerPrivate, network.ListenerPublic} {
		s.roleRequests[kind] = newRoleShares()
	}
	s.sandboxes = newSandboxes(s.rt.Config, s.store)
	google := googleauth.Google
	if opts.GoogleEndpoints != nil {
		google = *opts.GoogleEndpoints
	}
	s.oauth = oauth.New(oauth.Deps{
		Google:         google,
		SharedClientID: opts.SharedGoogleClientID,
		Tokens:         s.store,
		Runtime:        s.rt,
	})
	s.nodes = nodes.New(ctx, nodes.Config{
		Store:          s.store,
		Viewer:         s.viewer,
		Runtime:        s.rt,
		BaseURL:        s.bestURL,
		Authenticate:   s.authenticate,
		A2ARoute:       s.nodeRoute,
		WebhookRetries: s.timings.WebhookRetries,
		Advertised:     s.ads.Advertised,
	})
	closers.push(func(context.Context) error {
		s.nodes.Stop()
		return nil
	})
	s.supervisor = chat.NewMessengerSupervisor(ctx, chat.SupervisorDeps{Store: s.store, Logf: s.logf, RetryMin: s.timings.MessengerRetryMin})
	callerKey, err := s.store.ServerKey(ctx, "caller-ids")
	if err != nil {
		return fmt.Errorf("loading the key of caller IDs: %w", err)
	}
	s.clients = agentproxy.NewContactClients(agentproxy.ContactClientsDeps{Store: s.store, Private: s.private, Nodes: s.nodes, Ads: s.ads, Config: s.rt.Config, CallerKey: callerKey})
	closers.push(s.clients.Close)
	s.contacts = contacts.Service{Store: s.store, Locate: s.clients.Locate, HTTPClient: s.clients.HTTPClient, Changed: s.refreshInstructions, Forget: s.clients.Forget}
	s.notes = agentrun.NewNotes()
	s.allowed = newAllowedAnswers()
	s.prefs = approvals.NewPreferences(s.store, func(ctx context.Context) { s.answerAllowed(ctx, "") })
	records := approvals.NewRecords(approvals.RecordsDeps{Store: s.store, Tasks: s.tasks, Chain: s.chain, BaseURL: s.bestURL})
	waiting := waitingTasks{tasks: s.tasks, records: records}
	s.queued = newQueuedTurns(waiting)
	s.decider = &toolDecider{store: s.store, taskUser: records.TaskUser}
	s.claims = newCallClaims(CallClaimsDeps{
		Store:    s.store,
		Bridge:   func() agentrun.Bridge { return s.engine.Bridge() },
		Chain:    s.chain,
		AgentKey: func(ctx context.Context, contextID string) (string, error) { return s.engine.KeyOf(ctx, contextID) },
		Sessions: s.sessions,
		Peers:    s.callablePeers,
	})
	s.refreshInstructions(ctx)
	if err := s.buildExecutor(ctx, closers, opts); err != nil {
		return err
	}
	if s.voice, err = s.buildVoice(ctx, opts.Now); err != nil {
		return err
	}

	s.chatApprovals = chat.NewChatApprovals(ctx, chat.ChatApprovalsDeps{
		Store:      s.store,
		Tasks:      s.tasks,
		Records:    records,
		Supervisor: s.supervisor,
		Bus:        s.bus,
		Config:     s.rt.Config,
		Guest:      s.guestConversation,
		Timings:    s.timings.chat(),
	})
	s.unattended = &chat.ContextSet{}
	posted := &chat.PostedTurns{}
	s.sender, s.handler = bindHandler(func(sender *handlerSender) a2asrv.RequestHandler {
		s.approvals = approvals.New(approvals.Deps{
			Records:      records,
			Sender:       sender,
			Notifier:     s.chatApprovals,
			Remote:       s.clients,
			Unattended:   s.unattended.Has,
			Guest:        s.guestConversation,
			GuestTimeout: s.timings.GuestQuestionTimeout,
			User:         s.userConversation,
			UserTimeout:  s.timings.UserQuestionTimeout,
			Config:       s.rt.Config,
		})
		s.ends = newTaskEnds(s.bus, s.approvals, s.unattended)
		s.pairings = pairings.New(pairings.Deps{
			Store:     s.store,
			BaseURL:   s.peopleURL,
			Ads:       s.ads,
			LinkHints: s.supervisor.LinkHints,
			Mailbox:   s.nodes.Mailbox,
			Forget:    s.nodes.Forget,
			Changed:   s.refreshInstructions,
			Users:     stopUsers{tasks: s.tasks, sender: sender, agent: s.agent, posted: posted, sandboxes: s.sandboxes},
			Homes:     userHomes{s},
			Limiter:   pairings.NewLimiter(opts.Now),
		})
		s.chatTurns = chat.NewChatTurns(chat.ChatTurnsDeps{
			Store:       s.store,
			Tasks:       s.tasks,
			Chain:       s.chain,
			Pairings:    s.pairings,
			Approvals:   s.approvals,
			Preferences: s.prefs,
			Chat:        s.chatApprovals,
			Supervisor:  s.supervisor,
			Queue:       chat.NewConversationQueue(),
			Sender:      sender,
			Bus:         s.bus,
			Unattended:  s.unattended,
			Budget:      s.budget,
			GuestFiles:  chat.NewGuestFiles(chat.MaxGuestFiles, chat.MaxGuestFilesPerGuest, chat.GuestFilesWait),
			Posted:      posted,
			Config:      s.rt.Config,
			TurnsEnded:  s.waitTurns,
		})
		s.watches = agentproxy.NewWatches(ctx, agentproxy.WatchesDeps{
			Store:     s.store,
			Clients:   s.clients,
			Records:   records,
			Questions: s.approvals,
			Chat:      s.chatApprovals,
			Turns:     s.chatTurns,
			Asked:     &questionTasks{store: s.store, tasks: s.tasks, bus: s.bus, ends: s.ends},
			Chain:     s.chain,
			Timings:   s.timings.agentproxy(),
		})
		s.schedules = schedules.New(ctx, schedules.Deps{
			Store:      s.store,
			Turns:      s.chatTurns,
			Supervisor: s.supervisor,
			Chain:      s.chain,
			Now:        opts.Now,
			MinWait:    s.timings.ScheduleMinWait,
		})
		s.relayed = newRelayEvents()
		s.proxy = agentproxy.NewHarnessProxy(agentproxy.HarnessProxyDeps{Store: s.store, Claims: s.claims, Clients: s.clients, Watches: s.watches, Schedules: s.schedules, OnEvent: s.relayed.publish})
		s.callers = &callerInterceptor{approvals: s.approvals, tasks: s.tasks, waiting: waiting, budget: s.budget, engine: func() *agentrun.Runner { return s.engine }, dir: s.dir, removeHome: s.forgetHome}
		return a2alimit.NewHandler(withFinishedSubscribeRefused(s.agent.Handler()), a2alimit.Default())
	})
	// The watches stop with ctx, before the clients and the store they use
	// close.
	closers.push(s.watches.Wait)
	s.ops = agentops.New(agentops.Deps{
		Store:     s.store,
		Pairings:  s.pairings,
		Contacts:  s.contacts,
		Schedules: s.schedules.Service(),
		Runtime:   s.rt,
		Network:   s.networks,
		Hooks: agentops.Hooks{
			NewMessenger:     s.buildMessenger,
			MessengerAdded:   s.startMessenger,
			MessengerRemoved: s.supervisor.Remove,
			RunSchedule:      s.schedules.RunNow,
		},
	})
	s.agentRoutes = s.proxy.Routes(processOf)
	close(s.agentRoutesReady)
	s.inspector = inspector.New(inspector.Deps{
		Store:        s.store,
		Tasks:        s.tasks,
		Approvals:    s.approvals,
		ListPairings: s.pairings.List,
		Config:       s.rt.Config,
		BaseURL:      s.bestURL,
		Status:       s.status,
	})
	return nil
}

// buildExecutor starts the owner's agent process. The processes of guests
// and members start on their first turn.
func (s *Server) buildExecutor(ctx context.Context, closers *stack, opts Options) error {
	s.budget = newGuestBudget()
	if err := s.newAgent(ctx, opts); err != nil {
		return startError(err)
	}
	closers.push(func(ctx context.Context) error { return errors.Join(s.agent.Close(ctx), s.boundary.Close()) })
	// The turns end when the server stops, before the closers wait for them.
	context.AfterFunc(ctx, func() { s.engine.StopTurns(ctx) })
	// The stopped turns end with a final event, which a2a-go stores after
	// the turn returns; the task store must stay open until it did.
	closers.push(func(ctx context.Context) error {
		s.turns.Wait(ctx)
		return nil
	})
	closers.push(s.engine.Shutdown)
	// The loop stops processes, so it ends before they close, also when
	// the start fails later on.
	var loop sync.WaitGroup
	loop.Go(func() { s.sandboxLoop(ctx) })
	closers.push(func(context.Context) error {
		loop.Wait()
		return nil
	})
	return nil
}

// interceptors check the requests to the agent's handler.
func (s *Server) interceptors() []a2asrv.CallInterceptor {
	return []a2asrv.CallInterceptor{a2aerr.Sanitizer{}, a2alimit.NewMessageCheck(a2alimit.Default()), boundCallers{s}}
}

// observe wraps the executor of the agent with what the server does around
// each execution.
func (s *Server) observe(ctx context.Context, inner a2asrv.AgentExecutor) a2asrv.AgentExecutor {
	return &observedExecutor{inner: inner, bus: s.bus, claims: s.claims, approvals: s.approvals, ends: s.ends, watches: s.watches, proxy: s.proxy, clients: s.clients, relayed: s.relayed, store: s.store, notes: s.notes, call: s.call, moved: &movedConversations{sessions: s.sessions, tasks: s.tasks}, turns: &s.turns, stopping: ctx, answers: &ruleAnswers{store: s.store, tasks: s.tasks, granted: s.answerAllowed}, voice: s.voice, queued: s.queued, harness: func() string { return s.rt.Config().Harness }}
}

// boundCallers checks the requests of callers with the interceptor that
// the server builds with the handler.
type boundCallers struct{ s *Server }

func (b boundCallers) Before(ctx context.Context, callCtx *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
	return b.s.callers.Before(ctx, callCtx, req)
}

func (b boundCallers) After(ctx context.Context, callCtx *a2asrv.CallContext, resp *a2asrv.Response) error {
	return b.s.callers.After(ctx, callCtx, resp)
}

// serve starts the chat turns, serves every listener and the control socket,
// starts the messengers and resumes watches. Errors of listeners after the
// start arrive on the returned messenger.
func (s *Server) serve(ctx context.Context, closers *stack, chans []messenger.Messenger) (<-chan error, error) {
	errc := s.fatal
	s.chatTurns.Start(ctx)
	// The messengers stop after the chat turns, which show in their chats
	// how the stop ended them.
	closers.push(s.supervisor.StopAll)
	closers.push(s.chatTurns.Wait)
	closers.push(s.engine.StopServe)
	if err := s.listenLocal(ctx, closers, errc); err != nil {
		return nil, err
	}
	if err := s.listenNetwork(ctx, closers, errc); err != nil {
		return nil, err
	}
	// Commands polling the control socket for the local URL use the owner
	// token right away, so it is saved before the socket serves.
	var ownerErr error
	if s.credentials != nil {
		ownerErr = s.saveLocalOwnerToken(ctx)
		closers.push(s.forgetLocalOwnerToken)
	}
	if err := s.serveControl(ctx, closers, errc); err != nil {
		return nil, err
	}
	for _, ch := range chans {
		s.supervisor.Add(ch)
	}
	// Background work stops before the store closes: a query that starts
	// during shutdown could otherwise reopen the database after it closed.
	closers.push(func(context.Context) error {
		s.background.Wait()
		return nil
	})
	s.background.Go(func() { s.approvals.CloseStale(ctx) })
	s.watches.Resume(ctx)
	s.background.Go(func() { s.pruneLoop(ctx) })
	s.background.Go(func() { s.watchState(ctx) })
	s.background.Go(func() { s.schedules.Run(ctx) })
	s.background.Go(func() { s.runGossip(ctx) })
	s.background.Go(func() { s.allowed.run(ctx, s.answerWaiting) })
	s.background.Go(func() { s.refreshCardsLoop(ctx) })
	s.startBackups(ctx)
	return errc, s.printSummary(ctx, ownerErr)
}

// Stop shuts the server down.
func (s *Server) Stop() { s.cancel() }

func (s *Server) logf(format string, args ...any) {
	if _, err := fmt.Fprintf(s.out, format+"\n", args...); err != nil {
		slog.Debug("writing progress", "error", err)
	}
}

// listenLocal opens the localhost listener. The first run picks a free port
// below the ephemeral range and saves it, so the local URL stays the same
// and the port stays free while the server restarts.
func (s *Server) listenLocal(ctx context.Context, closers *stack, errc chan<- error) error {
	port := s.rt.Config().Port
	var ln net.Listener
	var err error
	if port == 0 {
		ln, err = freeport.Listen("127.0.0.1")
	} else {
		ln, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	if errors.Is(err, syscall.EADDRINUSE) {
		return agenterr.WithHint(fmt.Errorf("listening on localhost:%d: %w", port, err), agenterr.HintPortInUse, "")
	}
	if err != nil {
		return fmt.Errorf("listening on localhost:%d: %w", port, err)
	}
	if port == 0 {
		port = ln.Addr().(*net.TCPAddr).Port
		if err := s.rt.Update(func(c *agentdir.Config) error { c.Port = port; return nil }); err != nil {
			return errors.Join(err, ln.Close())
		}
	}
	u := "http://" + ln.Addr().String()
	s.urlMu.Lock()
	s.localURL = u
	s.urlMu.Unlock()
	closers.push(s.serveHTTP(ctx, ln, listener{kind: network.ListenerLocal, baseURL: u, inspector: true}, errc))
	return nil
}

// serveHTTP serves the routes of a listener in the background and returns
// the function which shuts the listener down.
func (s *Server) serveHTTP(ctx context.Context, ln net.Listener, l listener, errc chan<- error) func(context.Context) error {
	// Requests outlive ctx for a moment on the way out, so that the streams
	// of tasks the server stopped get their final events.
	reqCtx, cancelRequests := context.WithCancel(context.WithoutCancel(ctx))
	srv := httpserver.New(reqCtx, s.routes(l), httpserver.WithConnContext(connContext))
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			reportFatal(errc, fmt.Errorf("%s listener: %w", l.kind, err))
		}
	}()
	return func(ctx context.Context) error {
		defer cancelRequests()
		// The grace of requests starts once the stopped turns yielded
		// their final events, which their streams then deliver.
		shutDown := make(chan struct{})
		defer close(shutDown)
		go func() {
			s.waitTurns(ctx)
			select {
			case <-time.After(requestGrace):
				cancelRequests()
			case <-shutDown:
			}
		}()
		err := srv.Shutdown(ctx)
		if errors.Is(err, context.DeadlineExceeded) {
			return srv.Close()
		}
		return err
	}
}

// requestGrace is how long requests may run once the server stopped and
// its turns ended, so that streams deliver the final events of the turns
// on a busy machine; turnsGrace is how long it waits for the turns.
const (
	requestGrace = 10 * time.Second
	turnsGrace   = 10 * time.Second
)

// waitTurns returns once the turns in progress stored their final events,
// or after turnsGrace, or when ctx ends.
func (s *Server) waitTurns(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, turnsGrace)
	defer cancel()
	s.turns.Wait(ctx)
}

// reportFatal hands err to Run, which stops on the first one; later errors
// are only logged.
func reportFatal(errc chan<- error, err error) {
	select {
	case errc <- err:
	default:
		slog.Error("server error after shutdown started", "error", err)
	}
}

// URLs returns the URLs the agent is reachable at.
func (s *Server) URLs() (local, private, public string) {
	s.urlMu.Lock()
	defer s.urlMu.Unlock()
	return s.localURL, s.privateURL, s.publicURL
}

// bestURL is the URL others should use: public, then private, then local.
func (s *Server) bestURL() string {
	local, private, public := s.URLs()
	switch {
	case public != "":
		return public
	case private != "":
		return private
	}
	return local
}

// peopleURL is the URL that people can open from their own machines: public,
// then private unless the network provider says it works only from other
// agents, then local.
func (s *Server) peopleURL() string {
	local, private, public := s.URLs()
	if public != "" {
		return public
	}
	if n, ok := s.private.(network.PrivateNoter); ok && n.PrivateNote() != "" {
		return local
	}
	if private != "" {
		return private
	}
	return local
}

// pruneInterval is how often the server drops expired and old records.
const pruneInterval = time.Hour

// pruneLoop prunes the store now and every pruneInterval until ctx ends.
// It also deletes the Google sign-in tokens of emails that --allow-email
// no longer matches.
func (s *Server) pruneLoop(ctx context.Context) {
	t := time.NewTicker(pruneInterval)
	defer t.Stop()
	for {
		if err := s.store.Prune(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("pruning the database", "error", err)
		}
		if err := s.store.PruneSignIns(ctx, s.policy().AllowsSignIn); err != nil && ctx.Err() == nil {
			slog.Warn("pruning Google sign-ins", "error", err)
		}
		s.claims.forgetPruned(ctx)
		s.pruneWorkspaces(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// watchState stops the server once its state directory is deleted or
// replaced, which leaves nothing to stop it with and lets another server
// start in the directory.
func (s *Server) watchState(ctx context.Context) {
	t := time.NewTicker(s.timings.StateCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		fi, err := os.Stat(s.dir.LockPath())
		if err == nil && os.SameFile(fi, s.lockFile) {
			continue
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("checking the state directory", "error", err)
			continue
		}
		slog.Warn("the state directory was deleted; stopping", "dir", s.dir.StateDir())
		s.Stop()
		return
	}
}

func (s *Server) printSummary(ctx context.Context, ownerErr error) error {
	local, private, public := s.URLs()
	s.logf("✓ local    %s", local)
	if private != "" {
		s.logf("✓ private  %s", private)
	}
	if public != "" {
		s.logf("✓ public   %s", public)
	}
	if s.credentials != nil {
		if ownerErr != nil {
			s.logf("! saving an owner token for this machine: %v", ownerErr)
		} else {
			s.logf("→ call it from this machine: a2a send -a %s \"…\"", local)
		}
	}
	if s.setupProblems != nil {
		for _, p := range s.setupProblems(ctx) {
			s.logf("! %s", p)
		}
	}
	a, err := s.ops.Access(ctx)
	if err != nil {
		return err
	}
	noSandbox := localSandboxWarning(s.rt.Config().Sandbox, a)
	if noSandbox != "" {
		s.logf("! %s", noSandbox)
	}
	if a.Pairings > a.OwnerPairings || len(a.Others) > 0 {
		label := "✓ sandbox "
		for _, line := range a.Sandbox {
			s.logf("%s %s", label, line)
			label = "          "
		}
	}
	if a.GuestNote != "" {
		s.logf("! %s", a.GuestNote)
	}
	for _, note := range s.sandboxNotes(a.SandboxNotes) {
		if note != access.LocalSandboxNote || noSandbox == "" {
			s.logf("! %s", note)
		}
	}
	return s.supervisor.Announce(ctx)
}

// localSandboxWarning warns when an agent without a sandbox may be called
// by others than you: their conversations run in separate processes, but
// on the host as you, so they can read each other's files and yours.
func localSandboxWarning(kind string, a *access.Description) string {
	if kind != agentprofile.SandboxLocal || a.Pairings == a.OwnerPairings && len(a.Others) == 0 {
		return ""
	}
	return "the agent runs without a sandbox, so everyone who may call it can read your files and the conversations of others; use --sandbox docker unless you trust them all"
}

// viewer is the task store's view of the caller: owners see every task,
// everyone else their own. Calls without a principal come from the server
// itself.
func (s *Server) viewer(ctx context.Context) (string, bool, error) {
	if p, ok := auth.Caller(ctx); ok {
		return p.ID, p.IsOwner(), nil
	}
	return "", true, nil
}

// policy is the access policy in force.
func (s *Server) policy() auth.Policy {
	return access.Policy(s.rt.Config().Policy)
}

// networks are the networks the agent is on.
func (s *Server) networks() access.Network {
	n := access.Network{Public: s.public != nil, Messenger: s.rt.Config().HasMessengers()}
	if s.private != nil {
		n.Private = s.private.Name()
	}
	return n
}

func pid() int { return os.Getpid() }
