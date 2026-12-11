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

package a2aserve_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/google/go-cmp/cmp"

	"github.com/a2aproject/a2a-serve/core/a2aserve"
	"github.com/a2aproject/a2a-serve/core/egress"
	"github.com/a2aproject/a2a-serve/core/sandbox"
	"github.com/a2aproject/a2a-serve/internal/agentrun"
	"github.com/a2aproject/a2a-serve/internal/sandboxrt/sandboxtest"
	"github.com/a2aproject/a2a-serve/internal/testutil"
)

// fakeACP is the fake ACP agent of the server's tests.
var fakeACP string

func TestMain(m *testing.M) {
	dir, err := testutil.MkdirShortTemp()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeACP = filepath.Join(dir, "fakeacp")
	build := exec.Command("go", "build", "-o", fakeACP, "../../internal/agentsrv/testdata/fakeacp")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "building fakeacp:", err)
		os.Exit(1)
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(code)
}

// environment returns an Environment in its own directories.
func environment(t *testing.T, pool string) a2aserve.Environment {
	t.Helper()
	return a2aserve.Environment{Workspace: a2aserve.SharedDir(t.TempDir()), Home: filepath.Join(t.TempDir(), "home"), Pool: pool}
}

// newAgent starts an agent of fakeacp without a sandbox, with cfg, and
// closes it at the end of the test.
func newAgent(t *testing.T, cfg a2aserve.Config) *a2aserve.Agent {
	t.Helper()
	a, cancel := startAgent(t, cfg)
	t.Cleanup(func() {
		cancel()
		if err := a.Close(context.Background()); err != nil {
			t.Errorf("Agent.Close() error = %v", err)
		}
	})
	return a
}

// startAgent starts an agent of fakeacp without a sandbox, with cfg, and
// returns it with the function that cancels the context of New.
func startAgent(t *testing.T, cfg a2aserve.Config) (*a2aserve.Agent, context.CancelFunc) {
	t.Helper()
	cfg.Profile = a2aserve.Command(fakeACP)
	cfg.Runtime = sandbox.Local()
	cfg.StateDir = testutil.ShortTempDir(t)
	if cfg.Main.Workspace == nil {
		cfg.Main = environment(t, "")
	}
	ctx, cancel := context.WithCancel(context.Background())
	a, err := a2aserve.New(ctx, cfg)
	if err != nil {
		cancel()
		t.Fatalf("a2aserve.New() error = %v", err)
	}
	return a, cancel
}

// client returns an A2A client of the handler of a over JSON-RPC.
func client(t *testing.T, a *a2aserve.Agent) *a2aclient.Client {
	t.Helper()
	srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(a.Handler()))
	t.Cleanup(srv.Close)
	c, err := a2aclient.NewFromEndpoints(context.Background(), []*a2a.AgentInterface{a2a.NewAgentInterface(srv.URL, a2a.TransportProtocolJSONRPC)}, a2aclient.WithJSONRPCTransport(srv.Client()))
	if err != nil {
		t.Fatalf("a2aclient.NewFromEndpoints() error = %v", err)
	}
	return c
}

// sendTask sends text in the conversation contextID and returns its task.
func sendTask(t *testing.T, c *a2aclient.Client, contextID, text string) *a2a.Task {
	t.Helper()
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	msg.ContextID = contextID
	res, err := c.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: msg})
	if err != nil {
		t.Fatalf("Client.SendMessage(%q) error = %v", text, err)
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		t.Fatalf("Client.SendMessage(%q) = %T, want a task", text, res)
	}
	return task
}

// waitStored waits for the task id in store to reach state.
func waitStored(t *testing.T, store taskstore.Store, id a2a.TaskID, state a2a.TaskState) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		stored, err := store.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("Store.Get() error = %v", err)
		}
		if stored.Task.Status.State == state {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Store.Get() state = %v, want %v", stored.Task.Status.State, state)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitWorkingOutput waits for the task id in store to be working with
// output of the agent. A task is working before its prompt reaches the
// agent, which ignores a cancel that comes first.
func waitWorkingOutput(t *testing.T, store taskstore.Store, id a2a.TaskID) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		stored, err := store.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("Store.Get() error = %v", err)
		}
		if stored.Task.Status.State == a2a.TaskStateWorking && len(stored.Task.Artifacts) > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Store.Get() = %v with %d artifacts, want working with output", stored.Task.Status.State, len(stored.Task.Artifacts))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// send sends text in the conversation contextID and returns the text of
// the task's result.
func send(t *testing.T, c *a2aclient.Client, contextID, text string) string {
	t.Helper()
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	msg.ContextID = contextID
	res, err := c.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: msg})
	if err != nil {
		t.Fatalf("Client.SendMessage(%q) error = %v", text, err)
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		t.Fatalf("Client.SendMessage(%q) = %T, want a task", text, res)
	}
	if task.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("Client.SendMessage(%q) state = %v, want %v", text, task.Status.State, a2a.TaskStateCompleted)
	}
	var out strings.Builder
	for _, art := range task.Artifacts {
		for _, p := range art.Parts {
			out.WriteString(p.Text())
		}
	}
	return out.String()
}

func TestAgentAnswersAndDecidesTools(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		tools []a2aserve.ToolDecider
		text  string
		want  string
	}{
		{name: "reply", text: "env HOME", want: "env HOME="},
		{name: "allowed command", tools: []a2aserve.ToolDecider{a2aserve.ToolRules{Allow: []string{"command:whoami"}}}, text: "whoami", want: "Ran whoami (allow)."},
		{name: "denied command", tools: []a2aserve.ToolDecider{a2aserve.ToolRules{Deny: []string{"execute"}}}, text: "whoami", want: "whoami denied."},
		{
			name:  "first decider that decides answers",
			tools: []a2aserve.ToolDecider{nil, a2aserve.ToolRules{Allow: []string{"read"}}, a2aserve.ToolRules{Deny: []string{"execute"}}, a2aserve.ToolRules{Allow: []string{"execute"}}},
			text:  "whoami",
			want:  "whoami denied.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAgent(t, a2aserve.Config{Tools: tc.tools})

			got := send(t, client(t, a), "", tc.text)

			if !strings.HasPrefix(got, tc.want) {
				t.Fatalf("Client.SendMessage(%q) = %q, want it to start with %q", tc.text, got, tc.want)
			}
		})
	}
}

// keyedCallers runs the conversations whose IDs start with a key and a dash
// in the process of that key.
type keyedCallers struct {
	envs map[string]a2aserve.Environment
}

func (c keyedCallers) Key(_ context.Context, contextID string) (string, error) {
	key, _, _ := strings.Cut(contextID, "-")
	return key, nil
}

func (c keyedCallers) Environment(_ context.Context, key string) (a2aserve.Environment, error) {
	env, ok := c.envs[key]
	if !ok {
		return a2aserve.Environment{}, fmt.Errorf("unknown key %q", key)
	}
	return env, nil
}

func (c keyedCallers) Admit(context.Context, string, *a2asrv.ExecutorContext) (func(), error) {
	return func() {}, nil
}

// keyedAgent starts an agent whose callers a and b run in processes of the
// pool users.
func keyedAgent(t *testing.T) *a2aserve.Agent {
	t.Helper()
	callers := keyedCallers{envs: map[string]a2aserve.Environment{"a": environment(t, "users"), "b": environment(t, "users")}}
	return newAgent(t, a2aserve.Config{Callers: callers, Pools: map[string]a2aserve.Pool{"users": {MaxProcesses: 2}}})
}

// running returns the keys of the processes of a that run.
// stopIdleWithin calls StopIdle until it stops the process of key, fails,
// or d passes.
func stopIdleWithin(a *a2aserve.Agent, key string, d time.Duration) (bool, error) {
	deadline := time.Now().Add(d)
	for {
		stopped, err := a.StopIdle(key)
		if stopped || err != nil || time.Now().After(deadline) {
			return stopped, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func running(a *a2aserve.Agent) []string {
	var out []string
	for _, p := range a.Processes() {
		out = append(out, p.Key)
	}
	slices.Sort(out)
	return out
}

func TestCallersRunInProcessesOfTheirKeys(t *testing.T) {
	t.Parallel()
	a := keyedAgent(t)
	c := client(t, a)

	pids := map[string]string{}
	for _, key := range []string{"a", "b"} {
		pids[key] = send(t, c, key+"-1", "pid")
		if again := send(t, c, key+"-2", "pid"); again != pids[key] {
			t.Fatalf("Client.SendMessage(pid) of %s = %q, want the process of its first conversation, %q", key, again, pids[key])
		}
	}

	if pids["a"] == pids["b"] {
		t.Fatalf("Client.SendMessage(pid) of a and b = %q, want two processes", pids["a"])
	}
	if diff := cmp.Diff([]string{"", "a", "b"}, running(a)); diff != "" {
		t.Fatalf("Agent.Processes() wrong result (-want +got) diff = %s", diff)
	}
}

func TestStopStopsTheProcessOfAKey(t *testing.T) {
	t.Parallel()
	a := keyedAgent(t)
	c := client(t, a)
	first := send(t, c, "a-1", "pid")
	send(t, c, "b-1", "pid")

	release, err := a.Stop(context.Background(), "a")
	if err != nil {
		t.Fatalf("Agent.Stop() error = %v", err)
	}
	got := running(a)
	release()

	if diff := cmp.Diff([]string{"", "b"}, got); diff != "" {
		t.Fatalf("Agent.Processes() after Agent.Stop() wrong result (-want +got) diff = %s", diff)
	}
	if again := send(t, c, "a-1", "pid"); again == first {
		t.Fatalf("Client.SendMessage(pid) after Agent.Stop() = %q, want a new process", again)
	}
}

func TestStopIdleStopsAnIdleProcess(t *testing.T) {
	t.Parallel()
	a := keyedAgent(t)
	send(t, client(t, a), "a-1", "pid")

	// The turn ends a moment after the client got its reply.
	stopped, err := stopIdleWithin(a, "a", 10*time.Second)

	if err != nil || !stopped {
		t.Fatalf("Agent.StopIdle() = %v, %v, want true, nil", stopped, err)
	}
	if diff := cmp.Diff([]string{""}, running(a)); diff != "" {
		t.Fatalf("Agent.Processes() after Agent.StopIdle() wrong result (-want +got) diff = %s", diff)
	}
}

func TestMainGetsConfigMainWithoutAskingCallers(t *testing.T) {
	t.Parallel()
	a := keyedAgent(t)

	got := send(t, client(t, a), "-1", "pid")

	if got == "" {
		t.Fatalf("Client.SendMessage(pid) in the main process = %q, want its pid", got)
	}
}

func TestNewRefusesAnInvalidProfile(t *testing.T) {
	t.Parallel()
	for name, p := range map[string]a2aserve.Profile{"zero value": {}, "command without argv": a2aserve.Command()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, err := a2aserve.New(t.Context(), a2aserve.Config{Profile: p, Runtime: sandbox.Local(), Main: environment(t, "")})
			if err == nil {
				t.Fatalf("a2aserve.New() = %v, nil, want an error", a)
			}
		})
	}
}

func TestNewWithoutRuntimeRunsDocker(t *testing.T) {
	log := sandboxtest.FakeDocker(t, sandboxtest.NoImagesDocker)

	a, err := a2aserve.New(t.Context(), a2aserve.Config{Profile: a2aserve.Opencode(), Main: environment(t, ""), StateDir: testutil.ShortTempDir(t)})

	if err == nil {
		t.Fatalf("a2aserve.New() with a docker that fails = %v, nil, want an error", a)
	}
	calls, rerr := os.ReadFile(log)
	if rerr != nil {
		t.Fatalf("os.ReadFile(docker log) error = %v", rerr)
	}
	if len(calls) == 0 {
		t.Fatal("a2aserve.New() without a Runtime ran no docker command, want it to run the agent in Docker")
	}
}

func TestUnansweredQuestionFailsTheTaskInTheStore(t *testing.T) {
	t.Parallel()
	store := taskstore.NewInMemory(nil)
	callers := keyedCallers{envs: map[string]a2aserve.Environment{"a": environment(t, "users")}}
	a := newAgent(t, a2aserve.Config{
		Callers: callers,
		Pools:   map[string]a2aserve.Pool{"users": {QuestionTimeout: 2 * time.Second}},
		A2A:     a2aserve.A2A{TaskStore: store},
	})

	task := sendTask(t, client(t, a), "a-1", "ask")

	if task.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("Client.SendMessage(ask) state = %v, want %v", task.Status.State, a2a.TaskStateInputRequired)
	}
	waitStored(t, store, task.ID, a2a.TaskStateFailed)
}

func TestCloseEndsATaskThatWaitsForInput(t *testing.T) {
	t.Parallel()
	store := taskstore.NewInMemory(nil)
	a, cancel := startAgent(t, a2aserve.Config{A2A: a2aserve.A2A{TaskStore: store}})
	defer cancel()
	task := sendTask(t, client(t, a), "", "ask")
	if task.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("Client.SendMessage(ask) state = %v, want %v", task.Status.State, a2a.TaskStateInputRequired)
	}
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()

	if err := a.Close(ctx); err != nil {
		t.Fatalf("Agent.Close() error = %v", err)
	}

	if ctx.Err() != nil {
		t.Fatalf("Agent.Close() returned after its context ended, want it within")
	}
	stored, err := store.Get(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("Store.Get() error = %v", err)
	}
	if stored.Task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("Store.Get() state after Agent.Close() = %v, want %v", stored.Task.Status.State, a2a.TaskStateFailed)
	}
}

func TestCloseFailsATurnInProgress(t *testing.T) {
	t.Parallel()
	store := taskstore.NewInMemory(nil)
	a, cancel := startAgent(t, a2aserve.Config{A2A: a2aserve.A2A{TaskStore: store}})
	defer cancel()
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("slow"))
	res, err := client(t, a).SendMessage(context.Background(), &a2a.SendMessageRequest{Message: msg, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	if err != nil {
		t.Fatalf("Client.SendMessage(slow) error = %v", err)
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		t.Fatalf("Client.SendMessage(slow) = %T, want a task", res)
	}
	waitStored(t, store, task.ID, a2a.TaskStateWorking)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()

	if err := a.Close(ctx); err != nil {
		t.Fatalf("Agent.Close() error = %v", err)
	}

	stored, err := store.Get(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("Store.Get() error = %v", err)
	}
	if got := stored.Task.Status; got.State != a2a.TaskStateFailed || got.Message == nil || got.Message.Parts[0].Text() != agentrun.StoppedMessage {
		t.Fatalf("Store.Get() status after Agent.Close() = %v, want failed with %q", got, agentrun.StoppedMessage)
	}
}

func TestNewRefusesTmpfsWithoutASandbox(t *testing.T) {
	t.Parallel()
	env := environment(t, "")
	env.Mounts = []sandbox.Mount{{Dst: "/scratch", Src: sandbox.Tmpfs()}}
	_, err := a2aserve.New(context.Background(), a2aserve.Config{
		Profile:  a2aserve.Command(fakeACP),
		Runtime:  sandbox.Local(),
		StateDir: testutil.ShortTempDir(t),
		Main:     env,
	})
	got, ok := errors.AsType[*sandbox.UnsupportedMountError](err)
	if !ok {
		t.Fatalf("a2aserve.New() with a tmpfs mount error = %v, want an UnsupportedMountError", err)
	}
	want := &sandbox.UnsupportedMountError{Backend: "local", Dst: "/scratch", Kind: sandbox.MountTmpfs, Reason: "the command runs on the host, with no mount namespace"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("a2aserve.New() wrong error (-want +got) diff = %s", diff)
	}
}

func TestNewRefusesCredentialsWithoutTheBoundary(t *testing.T) {
	t.Parallel()
	unrestricted, err := egress.New(egress.Config{Policy: func() egress.Policy { return egress.Policy{Mode: egress.ModeUnrestricted} }})
	if err != nil {
		t.Fatalf("egress.New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := unrestricted.Close(); err != nil {
			t.Errorf("Boundary.Close() error = %v", err)
		}
	})
	for name, b := range map[string]*egress.Boundary{"no boundary": nil, "unrestricted": unrestricted} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := environment(t, "")
			env.Credentials = []egress.Credential{egress.ModelKey{Provider: "anthropic", Key: "k"}}
			a, err := a2aserve.New(t.Context(), a2aserve.Config{
				Profile:  a2aserve.Command(fakeACP),
				Runtime:  sandbox.Local(),
				Egress:   b,
				StateDir: testutil.ShortTempDir(t),
				Main:     env,
			})
			if err == nil {
				t.Fatalf("a2aserve.New() with credentials = %v, nil, want an error", a)
			}
		})
	}
}

func TestCallersRefuseAPoolThatConfigDoesNotHave(t *testing.T) {
	t.Parallel()
	callers := keyedCallers{envs: map[string]a2aserve.Environment{"a": environment(t, "")}}
	a := newAgent(t, a2aserve.Config{Callers: callers, Pools: map[string]a2aserve.Pool{"users": {}}})
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("pid"))
	msg.ContextID = "a-1"

	res, err := client(t, a).SendMessage(t.Context(), &a2a.SendMessageRequest{Message: msg})

	if err != nil {
		t.Fatalf("Client.SendMessage() error = %v", err)
	}
	task, ok := res.(*a2a.Task)
	if !ok || task.Status.State != a2a.TaskStateFailed || task.Status.Message == nil || !strings.Contains(task.Status.Message.Parts[0].Text(), "Config.Pools") {
		t.Fatalf("Client.SendMessage() in a pool Config.Pools lacks = %v, want a failed task that names Config.Pools", res)
	}
}

func TestAgentRunsAfterTheContextOfNewEnds(t *testing.T) {
	t.Parallel()
	a, cancel := startAgent(t, a2aserve.Config{})
	t.Cleanup(func() {
		if err := a.Close(context.Background()); err != nil {
			t.Errorf("Agent.Close() error = %v", err)
		}
	})

	cancel()

	if got := send(t, client(t, a), "", "pid"); got == "" {
		t.Fatalf("Client.SendMessage(pid) after the context of New ended = %q, want the pid of the process", got)
	}
}

func TestCloseCancelsAgentAPIRequests(t *testing.T) {
	t.Parallel()
	entered, ended := make(chan struct{}), make(chan struct{})
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(ended)
	})
	a, cancel := startAgent(t, a2aserve.Config{AgentAPI: api})
	defer cancel()
	fields := strings.Fields(send(t, client(t, a), "", "agents"))
	if len(fields) < 2 {
		t.Fatalf("Client.SendMessage(agents) = %q, want the socket and the host", fields)
	}
	socket := fields[len(fields)-2]
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	failed := make(chan error, 1)
	go func() {
		resp, err := hc.Get("http://agent/")
		if err == nil {
			err = resp.Body.Close()
		}
		failed <- err
	}()
	select {
	case <-entered:
	case err := <-failed:
		t.Fatalf("GET of the AgentAPI on %s ended before the handler ran, error = %v", socket, err)
	case <-time.After(10 * time.Second):
		t.Fatalf("GET of the AgentAPI on %s didn't reach the handler", socket)
	}
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()

	if err := a.Close(ctx); err != nil {
		t.Fatalf("Agent.Close() error = %v", err)
	}

	select {
	case <-ended:
	default:
		t.Fatal("Agent.Close() returned with an AgentAPI request still running, want its context canceled")
	}
	if ctx.Err() != nil {
		t.Fatal("Agent.Close() returned after its context ended, want it within")
	}
}
