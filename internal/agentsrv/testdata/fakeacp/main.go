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

// Command fakeacp is a scripted ACP agent for the agent server's conformance
// tests. The prompt text selects the behavior:
//
//	hello            two message chunks
//	tool             a tool call with progress
//	ask              a permission request; the answer decides the reply
//	ask twice        two permission requests in one turn
//	ask six times    six permission requests in one turn
//	ask slow         a permission request, then chunks until canceled
//	ask big          a permission request with a 20 KiB tool input
//	ask <d>          a permission request after duration d
//	slow [<d>]       chunks for duration d, or until canceled
//	stall            nothing until canceled, like opencode retrying a model
//	                 that refuses requests
//	build <d>        a tool call that runs for duration d without updates
//	pending <d>      a tool call that stays pending for duration d, then
//	                 completes, like the claude adapter
//	remember <x>     stores x in the session
//	recall           replies with the stored value
//	crash            exits mid-turn
//	flood            a message chunk without end
//	orphan <file>    starts a process in a session of its own, writes its
//	                 PID to file, and exits mid-turn
//	mcp              replies with the MCP servers of session/new
//	mcpcall <server> <tool> <text>
//	                 asks permission for the tool of the HTTP MCP server of
//	                 session/new, named <server>_<tool> as opencode names
//	                 it; once allowed, calls it with {"text": <text>} and
//	                 reports its output
//	pid              replies with the host name and process ID
//	model            replies with the model of the session
//	agents           replies with the agents URL and the socket that
//	                 reaches it
//	ls <dir>         replies with the entries of dir
//	env <name>       replies with the variable name and its value, or unset
//	write <file>     writes file and replies whether it could
//	writeask <file>  writes file, then a permission request like ask
//	rename <a> <b>   renames a to b and replies whether it could
//	fetch <url>      sends GET url and replies with the status and the body
//	read <file>      replies with the content of file
//	scheduled ...    replies with "ran" and the prompt, for schedule runs
//	markdown         replies with Markdown that uses most of the syntax
//	call <agent> <t> sends t to an agent through the agents URL of the prompt
//	acall <agent> <t> the same, without waiting for the result
//	parallel <dir> <agent> <t>
//	                 a permission request; while it waits, once <dir>/go
//	                 exists, a call like call, whose output goes to
//	                 <dir>/result
//
// Sessions are kept in .fakeacp in the working directory, or in the home
// directory when the workspace is read-only, so session/load
// works after a restart. Like opencode, sessions have a model config option
// that refuses models other than fakeModels.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
)

// markdownSample is a reply with the Markdown that agents write, and the
// characters MarkdownV2 needs escaped.
const markdownSample = "# Release v1.2.3\n\n" +
	"**Bold**, *italic*, ~~struck~~ and `inline_code()`.\n\n" +
	"- one. two! (three)\n" +
	"- [a link](https://example.com/a_b?c=d) and 1 + 1 = 2 > 1 #tag {x} |pipe|\n\n" +
	"```go\nfmt.Println(\"a_b*c\")\n```\n\n" +
	"> quoted text\n\nDone."

// earlierPrefix starts the prompt part in which the server gives a new
// session the earlier messages of its conversation.
const earlierPrefix = "[a2a earlier conversation]"

// agentsLinePrefix starts the line the agent server adds to the first
// prompt of a session.
const agentsLinePrefix = "[a2a agents]"

// speakLinePrefix starts the line the server adds to a message whose reply
// is read aloud.
const speakLinePrefix = "[a2a voice]"

// fakeModels are the models of the model config option; the first is the default.
var fakeModels = []string{"fake/default", "fake/other"}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type session struct {
	Memory     string            `json:"memory"`
	MCPServers []json.RawMessage `json:"mcpServers"`
	// AgentsURL is from the last agents line of the session, which a real
	// agent keeps in its history.
	AgentsURL string `json:"agentsURL"`
	Model     string `json:"model"`
	// Dir is the working directory the session was created in. Like
	// opencode, the agent loads the session elsewhere but fails its prompts.
	Dir string `json:"dir"`
}

func (s *session) configOptions() []map[string]any {
	model := s.Model
	if model == "" {
		model = fakeModels[0]
	}
	var options []map[string]any
	for _, m := range fakeModels {
		options = append(options, map[string]any{"value": m, "name": m})
	}
	return []map[string]any{{"id": "model", "name": "Model", "type": "select", "currentValue": model, "options": options}}
}

type agent struct {
	out     *json.Encoder
	outMu   sync.Mutex
	mu      sync.Mutex
	nextID  int
	pending map[string]chan message
	cancels map[string]chan struct{}
	dir     string
	// runAlways is set once whoami is allowed always, which lasts until
	// the process exits, as with opencode.
	runAlways bool
}

func main() {
	// Tests print the stderr of agents when they fail, which tells a stop by
	// the server from a signal of another process.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		sig := <-signals
		fmt.Fprintf(os.Stderr, "fakeacp %d: got %v\n", os.Getpid(), sig)
		os.Exit(1)
	}()
	a := &agent{out: json.NewEncoder(os.Stdout), pending: map[string]chan message{}, cancels: map[string]chan struct{}{}}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var m message
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			fmt.Fprintln(os.Stderr, "fakeacp: bad message:", err)
			continue
		}
		if m.Method == "" {
			a.mu.Lock()
			ch := a.pending[string(m.ID)]
			delete(a.pending, string(m.ID))
			a.mu.Unlock()
			if ch != nil {
				ch <- m
			}
			continue
		}
		// A cancel that follows a prompt finds it, also before the prompt
		// runs, as with an agent that reads its input in order.
		if m.Method == "session/prompt" {
			go a.prompt(m, a.registerPrompt(m))
			continue
		}
		go a.handle(m)
	}
	fmt.Fprintf(os.Stderr, "fakeacp %d: stdin closed: %v\n", os.Getpid(), sc.Err())
}

// registerPrompt returns the channel that session/cancel closes to stop the
// prompt m.
func (a *agent) registerPrompt(m message) chan struct{} {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	canceled := make(chan struct{})
	if json.Unmarshal(m.Params, &p) != nil {
		return canceled
	}
	a.mu.Lock()
	a.cancels[p.SessionID] = canceled
	a.mu.Unlock()
	return canceled
}

func (a *agent) write(v any) {
	a.outMu.Lock()
	defer a.outMu.Unlock()
	if err := a.out.Encode(v); err != nil {
		fmt.Fprintln(os.Stderr, "fakeacp: write:", err)
		os.Exit(1)
	}
}

func (a *agent) respond(id json.RawMessage, result any) {
	a.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (a *agent) fail(id json.RawMessage, msg string) {
	a.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": msg}})
}

func (a *agent) notify(sessionID string, update map[string]any) {
	a.write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sessionID, "update": update}})
}

func (a *agent) call(method string, params any) message {
	a.mu.Lock()
	a.nextID++
	id := fmt.Sprintf("%d", a.nextID)
	ch := make(chan message, 1)
	a.pending[id] = ch
	a.mu.Unlock()
	a.write(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "method": method, "params": params})
	return <-ch
}

func (a *agent) chunk(sessionID, text string) {
	a.notify(sessionID, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}})
}

// flood writes a message chunk whose text never ends.
func (a *agent) flood(sessionID string) {
	a.outMu.Lock()
	defer a.outMu.Unlock()
	start := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"` + sessionID + `","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"`
	if _, err := os.Stdout.WriteString(start); err != nil {
		fmt.Fprintln(os.Stderr, "fakeacp: write:", err)
		os.Exit(1)
	}
	text := strings.Repeat("x", 1<<20)
	for {
		if _, err := os.Stdout.WriteString(text); err != nil {
			fmt.Fprintln(os.Stderr, "fakeacp: write:", err)
			os.Exit(1)
		}
	}
}

// askPush asks permission to run git push in tool call toolCallID, and
// returns the chosen option, or false if the request was canceled.
func (a *agent) askPush(sessionID, toolCallID string) (string, bool) {
	return a.askTool(sessionID, toolCallID, "git push", "git push origin main")
}

func (a *agent) askTool(sessionID, toolCallID, title, command string) (string, bool) {
	a.notify(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": toolCallID, "title": title, "kind": "execute", "status": "pending", "rawInput": map[string]any{"command": command}})
	resp := a.call("session/request_permission", map[string]any{
		"sessionId": sessionID,
		"toolCall":  map[string]any{"toolCallId": toolCallID},
		"options": []map[string]any{
			{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
			{"optionId": "always", "name": "Always", "kind": "allow_always"},
			{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
		},
	})
	var r struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(resp.Result, &r); err != nil || r.Outcome.Outcome == "cancelled" {
		return "", false
	}
	return r.Outcome.OptionID, true
}

// configAllows reports whether the opencode.json of the working directory
// allows tool, which then runs without asking, as with opencode.
func (a *agent) configAllows(tool string) bool {
	data, err := os.ReadFile(filepath.Join(a.dir, "opencode.json"))
	if err != nil {
		return false
	}
	var cfg struct {
		Permission map[string]any `json:"permission"`
	}
	return json.Unmarshal(data, &cfg) == nil && cfg.Permission[tool] == "allow"
}

// sessionDirs are where sessions are kept: the working directory, or the
// home directory when the workspace is read-only.
func (a *agent) sessionDirs() []string {
	dirs := []string{filepath.Join(a.dir, ".fakeacp")}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".fakeacp"))
	}
	return dirs
}

func (a *agent) sessionPath(id string) string {
	dirs := a.sessionDirs()
	for _, d := range dirs {
		if _, err := os.Stat(filepath.Join(d, id+".json")); err == nil {
			return filepath.Join(d, id+".json")
		}
	}
	for _, d := range dirs {
		if writable(d) {
			return filepath.Join(d, id+".json")
		}
	}
	return filepath.Join(dirs[0], id+".json")
}

// writable reports whether files can be created in dir, creating it if
// needed.
func writable(dir string) bool {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return false
	}
	return f.Close() == nil && os.Remove(f.Name()) == nil
}

func (a *agent) load(id string) (*session, error) {
	data, err := os.ReadFile(a.sessionPath(id))
	if err != nil {
		return nil, err
	}
	var s session
	return &s, json.Unmarshal(data, &s)
}

func (a *agent) save(id string, s *session) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeAtomic(a.sessionPath(id), data)
}

// writeAtomic writes path so that readers, also the tests, never see it
// partly written.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (a *agent) handle(m message) {
	switch m.Method {
	case "initialize":
		a.respond(m.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}})
	case "session/new":
		var p struct {
			Cwd        string            `json:"cwd"`
			MCPServers []json.RawMessage `json:"mcpServers"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			a.fail(m.ID, err.Error())
			return
		}
		a.dir = p.Cwd
		// Concurrent sessions can read the same clock value.
		id := "s" + rand.Text()
		s := &session{MCPServers: p.MCPServers, Dir: p.Cwd}
		if err := a.save(id, s); err != nil {
			a.fail(m.ID, err.Error())
			return
		}
		a.respond(m.ID, map[string]any{"sessionId": id, "configOptions": s.configOptions()})
	case "session/load":
		var p struct {
			SessionID string `json:"sessionId"`
			Cwd       string `json:"cwd"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			a.fail(m.ID, err.Error())
			return
		}
		a.dir = p.Cwd
		s, err := a.load(p.SessionID)
		if err != nil {
			a.fail(m.ID, "unknown session")
			return
		}
		a.respond(m.ID, map[string]any{"configOptions": s.configOptions()})
	case "session/set_config_option":
		a.setConfigOption(m)
	case "session/cancel":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(m.Params, &p) == nil {
			a.mu.Lock()
			if ch := a.cancels[p.SessionID]; ch != nil {
				close(ch)
				delete(a.cancels, p.SessionID)
			}
			a.mu.Unlock()
		}
	default:
		if len(m.ID) > 0 {
			a.fail(m.ID, "method not found: "+m.Method)
		}
	}
}

func (a *agent) setConfigOption(m message) {
	var p struct {
		SessionID string `json:"sessionId"`
		ConfigID  string `json:"configId"`
		Value     string `json:"value"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil {
		a.fail(m.ID, err.Error())
		return
	}
	s, err := a.load(p.SessionID)
	if err != nil {
		a.fail(m.ID, "unknown session")
		return
	}
	if p.ConfigID != "model" {
		a.fail(m.ID, "unknown config option: "+p.ConfigID)
		return
	}
	if !slices.Contains(fakeModels, p.Value) {
		a.fail(m.ID, "Invalid params: model not found: "+p.Value)
		return
	}
	s.Model = p.Value
	if err := a.save(p.SessionID, s); err != nil {
		a.fail(m.ID, err.Error())
		return
	}
	a.respond(m.ID, map[string]any{"configOptions": s.configOptions()})
}

func (a *agent) prompt(m message, canceled chan struct{}) {
	var p struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"prompt"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil {
		a.fail(m.ID, err.Error())
		return
	}
	var texts []string
	agentsURL, earlier := "", ""
	spoken := false
	for _, b := range p.Prompt {
		if b.Type != "text" {
			continue
		}
		if strings.HasPrefix(b.Text, earlierPrefix) {
			earlier = b.Text
			continue
		}
		if strings.HasPrefix(b.Text, agentsLinePrefix) {
			agentsURL = parseAgentsURL(b.Text)
			continue
		}
		if strings.HasPrefix(b.Text, speakLinePrefix) {
			spoken = true
			continue
		}
		texts = append(texts, b.Text)
	}
	text := strings.TrimSpace(strings.Join(texts, "\n"))
	sid := p.SessionID
	s, err := a.load(sid)
	if err != nil {
		a.fail(m.ID, "unknown session")
		return
	}
	if s.Dir != "" && s.Dir != a.dir {
		a.fail(m.ID, "Internal error: service failure")
		return
	}
	lined := agentsURL != ""
	if lined && agentsURL != s.AgentsURL {
		s.AgentsURL = agentsURL
		if err := a.save(sid, s); err != nil {
			a.fail(m.ID, err.Error())
			return
		}
	}
	agentsURL = s.AgentsURL
	end := func(reason string) { a.respond(m.ID, map[string]any{"stopReason": reason}) }

	cmd, arg, _ := strings.Cut(text, " ")
	// A scheduled run asks like its prompt, after the server's preamble line.
	if _, prompt, ok := strings.Cut(text, "\n"); ok && strings.HasPrefix(text, "Scheduled run of ") && prompt == "ask" {
		cmd = prompt
	}
	switch strings.ToLower(cmd) {
	case "model":
		a.chunk(sid, "model: "+s.configOptions()[0]["currentValue"].(string))
		end("end_turn")
	case "tool":
		a.notify(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "list files", "kind": "read", "status": "pending"})
		a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "in_progress"})
		a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed"})
		a.chunk(sid, "Listed the files.")
		end("end_turn")
	case "ask":
		if arg == "twice" {
			first, ok := a.askPush(sid, "t2")
			if !ok {
				end("cancelled")
				return
			}
			second, ok := a.askPush(sid, "t3")
			if !ok {
				end("cancelled")
				return
			}
			a.chunk(sid, "Pushed twice ("+first+", "+second+").")
			end("end_turn")
			return
		}
		if arg == "six times" {
			for i := range 6 {
				if _, ok := a.askPush(sid, fmt.Sprintf("t%d", i+2)); !ok {
					end("cancelled")
					return
				}
			}
			a.chunk(sid, "Finished all six approvals.")
			end("end_turn")
			return
		}
		if d, err := time.ParseDuration(arg); err == nil {
			select {
			case <-canceled:
				end("cancelled")
				return
			case <-time.After(d):
			}
		}
		var option string
		var ok bool
		if arg == "big" {
			option, ok = a.askTool(sid, "t2", "git push", "git push origin "+strings.Repeat("x", 20<<10))
		} else {
			option, ok = a.askPush(sid, "t2")
		}
		if !ok {
			end("cancelled")
			return
		}
		if arg == "slow" {
			for {
				select {
				case <-canceled:
					end("cancelled")
					return
				case <-time.After(50 * time.Millisecond):
					a.chunk(sid, ".")
				}
			}
		}
		if option == "deny" {
			a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t2", "status": "failed"})
			a.chunk(sid, "Push denied.")
		} else {
			a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t2", "status": "completed"})
			a.chunk(sid, "Pushed ("+option+").")
		}
		end("end_turn")
	case "whoami":
		a.mu.Lock()
		remembered := a.runAlways
		a.mu.Unlock()
		option := "remembered"
		if a.configAllows("bash") {
			remembered, option = true, "allowed by opencode.json"
		}
		if !remembered {
			var ok bool
			if option, ok = a.askTool(sid, "t4", "whoami", "whoami"); !ok {
				end("cancelled")
				return
			}
		}
		switch option {
		case "deny":
			a.chunk(sid, "whoami denied.")
		case "always":
			a.mu.Lock()
			a.runAlways = true
			a.mu.Unlock()
			fallthrough
		default:
			a.chunk(sid, "Ran whoami ("+option+").")
		}
		end("end_turn")
	case "slow":
		var done <-chan time.Time
		if d, err := time.ParseDuration(arg); err == nil {
			done = time.After(d)
		}
		for {
			select {
			case <-canceled:
				end("cancelled")
				return
			case <-done:
				a.chunk(sid, "Done.")
				end("end_turn")
				return
			case <-time.After(50 * time.Millisecond):
				a.chunk(sid, ".")
			}
		}
	case "stall":
		<-canceled
		end("cancelled")
	case "apierror":
		a.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{
			"code":    -32603,
			"message": "Internal error: models/gemini-2.5-flash is not found for API version v1beta",
			"data":    map[string]any{"service": "session", "errorName": "APIError"},
		}})
	case "build", "pending":
		d, err := time.ParseDuration(arg)
		if err != nil {
			a.fail(m.ID, err.Error())
			return
		}
		a.notify(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "b1", "title": "make", "kind": "execute", "status": "pending"})
		if cmd == "build" {
			a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "b1", "status": "in_progress"})
		}
		select {
		case <-canceled:
			end("cancelled")
			return
		case <-time.After(d):
		}
		a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "b1", "status": "completed"})
		a.chunk(sid, "Built.")
		end("end_turn")
	case "remember":
		s.Memory = arg
		if err := a.save(sid, s); err != nil {
			a.fail(m.ID, err.Error())
			return
		}
		a.chunk(sid, "OK.")
		end("end_turn")
	case "earlier":
		a.chunk(sid, "Earlier: "+earlier)
		end("end_turn")
	case "recall":
		a.chunk(sid, "You said: "+s.Memory)
		end("end_turn")
	case "mcp":
		data, err := json.Marshal(s.MCPServers)
		if err != nil {
			a.fail(m.ID, err.Error())
			return
		}
		a.chunk(sid, string(data))
		end("end_turn")
	case "scheduled":
		a.chunk(sid, "ran "+text)
		end("end_turn")
	case "speak":
		// The tags split across chunks, as streamed text splits them.
		if spoken {
			a.chunk(sid, "The long answer, with details.\n<spe")
			a.chunk(sid, "ak>The short answer.</sp")
			a.chunk(sid, "eak>")
		} else {
			a.chunk(sid, "The long answer, unaware it is read aloud.")
		}
		end("end_turn")
	case "markdown":
		a.chunk(sid, markdownSample)
		end("end_turn")
	case "big":
		n, err := strconv.Atoi(arg)
		if err != nil {
			a.chunk(sid, "big error: "+err.Error())
			end("end_turn")
			return
		}
		// The server handles parts of 1 MiB between tool calls much faster
		// than one long chunk.
		for i, part := 0, strings.Repeat("x", 1<<20); n > 0; i, n = i+1, n-len(part) {
			id := "t" + strconv.Itoa(i)
			a.notify(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": "list files", "kind": "read", "status": "completed"})
			a.chunk(sid, part[:min(n, len(part))])
		}
		end("end_turn")
	case "line":
		if lined {
			a.chunk(sid, "with agents line")
		} else {
			a.chunk(sid, "without agents line")
		}
		end("end_turn")
	case "pid":
		host, err := os.Hostname()
		if err != nil {
			a.fail(m.ID, err.Error())
			return
		}
		// Sandboxes with a PID namespace of their own, such as bubblewrap,
		// can give two processes the same PID on one host.
		ns, err := os.Readlink("/proc/self/ns/pid")
		if err != nil {
			ns = "-"
		}
		a.chunk(sid, fmt.Sprintf("pid %s/%s/%d", host, ns, os.Getpid()))
		end("end_turn")
	case "agents":
		host, err := os.Hostname()
		if err != nil {
			a.fail(m.ID, err.Error())
			return
		}
		a.chunk(sid, agentsURL+" "+os.Getenv("A2ACLI_UNIX_SOCKET")+" "+host)
		end("end_turn")
	case "ls":
		entries, err := os.ReadDir(arg)
		if err != nil {
			a.chunk(sid, "ls error: "+err.Error())
			end("end_turn")
			return
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		a.chunk(sid, "ls: "+strings.Join(names, " "))
		end("end_turn")
	case "env":
		if v, ok := os.LookupEnv(arg); ok {
			a.chunk(sid, "env "+arg+"="+v)
		} else {
			a.chunk(sid, "env "+arg+" unset")
		}
		end("end_turn")
	case "environ":
		a.chunk(sid, "environ "+strings.Join(os.Environ(), "\n"))
		end("end_turn")
	case "write":
		if err := os.WriteFile(arg, []byte("written by fakeacp\n"), 0o644); err != nil {
			a.chunk(sid, "write error: "+err.Error())
		} else {
			a.chunk(sid, "write ok")
		}
		end("end_turn")
	case "writeask":
		if err := os.WriteFile(arg, []byte("written by fakeacp\n"), 0o644); err != nil {
			a.chunk(sid, "write error: "+err.Error())
			end("end_turn")
			return
		}
		option, ok := a.askPush(sid, "t2")
		if !ok {
			end("cancelled")
			return
		}
		a.chunk(sid, "write ok, pushed ("+option+").")
		end("end_turn")
	case "read":
		if data, err := os.ReadFile(arg); err != nil {
			a.chunk(sid, "read error: "+err.Error())
		} else {
			a.chunk(sid, string(data))
		}
		end("end_turn")
	case "rename":
		src, dst, _ := strings.Cut(arg, " ")
		if err := os.Rename(src, dst); err != nil {
			a.chunk(sid, "rename error: "+err.Error())
		} else {
			a.chunk(sid, "rename ok")
		}
		end("end_turn")
	case "fetch":
		a.chunk(sid, fetch(arg))
		end("end_turn")
	case "post":
		a.chunk(sid, postJSON(arg))
		end("end_turn")
	case "dial":
		c, err := net.DialTimeout("tcp", arg, 10*time.Second)
		if err != nil {
			a.chunk(sid, "dial error: "+err.Error())
			end("end_turn")
			return
		}
		if err := c.Close(); err != nil {
			a.chunk(sid, "dial error: "+err.Error())
			end("end_turn")
			return
		}
		a.chunk(sid, "dial ok")
		end("end_turn")
	case "caps":
		a.chunk(sid, capabilities())
		end("end_turn")
	case "crash":
		a.chunk(sid, "about to crash")
		os.Exit(3)
	case "flood":
		a.flood(sid)
	case "orphan":
		child := exec.Command("sleep", "60")
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			a.chunk(sid, "orphan error: "+err.Error())
			end("end_turn")
			return
		}
		if err := os.WriteFile(arg, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			a.chunk(sid, "orphan error: "+err.Error())
			end("end_turn")
			return
		}
		os.Exit(3)
	case "call", "acall":
		agentName, msg, _ := strings.Cut(arg, " ")
		out, err := callAgent(agentsURL, agentName, msg, strings.ToLower(cmd) == "acall")
		if err != nil {
			a.chunk(sid, "tool error: "+err.Error())
		} else {
			a.chunk(sid, "tool result: "+out)
		}
		end("end_turn")
	case "parallel":
		dir, rest, _ := strings.Cut(arg, " ")
		agentName, msg, _ := strings.Cut(rest, " ")
		called := make(chan struct{})
		go func() {
			defer close(called)
			callWhenSignaled(agentsURL, dir, agentName, msg)
		}()
		option, ok := a.askPush(sid, "t2")
		<-called
		if !ok {
			end("cancelled")
			return
		}
		a.chunk(sid, "Pushed ("+option+").")
		end("end_turn")
	case "mcpcall":
		a.mcpCall(sid, s, arg)
		end("end_turn")
	default:
		a.chunk(sid, "Hello ")
		a.chunk(sid, "from fakeacp.")
		end("end_turn")
	}
}

// mcpCall asks permission for a tool of an MCP server of the session, by
// arg "<server> <tool> <text>", then calls it and reports the output.
func (a *agent) mcpCall(sid string, s *session, arg string) {
	server, rest, _ := strings.Cut(arg, " ")
	tool, text, _ := strings.Cut(rest, " ")
	var (
		url     string
		headers http.Header
	)
	for _, raw := range s.MCPServers {
		var srv struct {
			Type, Name, URL string
			Headers         []struct{ Name, Value string }
		}
		if json.Unmarshal(raw, &srv) == nil && srv.Name == server && srv.Type == "http" {
			url, headers = srv.URL, http.Header{}
			for _, h := range srv.Headers {
				headers.Add(h.Name, h.Value)
			}
		}
	}
	if url == "" {
		a.chunk(sid, "mcp error: no HTTP MCP server "+server)
		return
	}
	id := "m1"
	a.notify(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": server + "_" + tool, "kind": "other", "status": "pending", "rawInput": map[string]any{"text": text}})
	resp := a.call("session/request_permission", map[string]any{
		"sessionId": sid,
		"toolCall":  map[string]any{"toolCallId": id},
		"options": []map[string]any{
			{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
			{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
		},
	})
	var r struct {
		Outcome struct {
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(resp.Result, &r); err != nil || r.Outcome.OptionID != "allow" {
		a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "failed"})
		a.chunk(sid, "mcp denied")
		return
	}
	a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "in_progress"})
	out, err := callMCPTool(url, headers, tool, text)
	if err != nil {
		a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "failed"})
		a.chunk(sid, "mcp error: "+err.Error())
		return
	}
	a.notify(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "completed",
		"content": []map[string]any{{"type": "content", "content": map[string]any{"type": "text", "text": out}}}})
	a.chunk(sid, "mcp result: "+out)
}

// callMCPTool calls the tool of the streamable HTTP MCP server at url,
// with a session of its own and headers on every request.
func callMCPTool(url string, headers http.Header, tool, text string) (string, error) {
	c := &http.Client{Timeout: 30 * time.Second}
	session := ""
	post := func(msg map[string]any) (json.RawMessage, error) {
		msg["jsonrpc"] = "2.0"
		body, err := json.Marshal(msg)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(body)))
		if err != nil {
			return nil, err
		}
		maps.Copy(req.Header, headers)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err := resp.Body.Close(); err != nil {
				fmt.Fprintln(os.Stderr, "fakeacp: closing an MCP answer:", err)
			}
		}()
		if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
			session = id
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusAccepted {
			return nil, nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(data)))
		}
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			for line := range strings.Lines(string(data)) {
				if d, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok && strings.Contains(d, `"id"`) {
					data = []byte(d)
				}
			}
		}
		var r struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, err
		}
		if r.Error != nil {
			return nil, errors.New(r.Error.Message)
		}
		return r.Result, nil
	}
	if _, err := post(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "fakeacp", "version": "1"},
	}}); err != nil {
		return "", fmt.Errorf("initialize: %w", err)
	}
	if _, err := post(map[string]any{"method": "notifications/initialized"}); err != nil {
		return "", fmt.Errorf("initialized: %w", err)
	}
	res, err := post(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": map[string]any{"text": text}}})
	if err != nil {
		return "", fmt.Errorf("tools/call: %w", err)
	}
	var out struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", err
	}
	var texts []string
	for _, c := range out.Content {
		texts = append(texts, c.Text)
	}
	return strings.Join(texts, ""), nil
}

// parseAgentsURL returns the agents URL of the line the agent server adds
// to prompts.
func parseAgentsURL(line string) string {
	_, rest, ok := strings.Cut(line, "Agents URL for this conversation: ")
	if !ok {
		return ""
	}
	u, _, _ := strings.Cut(rest, " ")
	return u
}

// callWhenSignaled calls an agent once dir/go exists, and writes the result
// or error to dir/result.
func callWhenSignaled(agentsURL, dir, name, text string) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			fmt.Fprintln(os.Stderr, "fakeacp: no signal in", dir)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	out, err := callAgent(agentsURL, name, text, false)
	result := "tool result: " + out
	if err != nil {
		result = "tool error: " + err.Error()
	}
	if err := writeAtomic(filepath.Join(dir, "result"), []byte(result)); err != nil {
		fmt.Fprintln(os.Stderr, "fakeacp: writing the result:", err)
	}
}

// callAgent sends text to an agent the way the a2a CLI does: it resolves
// the agent's card under the agents URL and sends a message.
func callAgent(agentsURL, name, text string, async bool) (string, error) {
	if agentsURL == "" {
		return "", fmt.Errorf("no agents URL in the prompt")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hc := httpClient()
	card, err := agentcard.NewResolver(hc).Resolve(ctx, agentsURL+"/"+name)
	if err != nil {
		return "", err
	}
	client, err := a2aclient.NewFromCard(ctx, card, a2aclient.WithJSONRPCTransport(hc), a2aclient.WithRESTTransport(hc))
	if err != nil {
		return "", err
	}
	defer func() {
		if err := client.Destroy(); err != nil {
			fmt.Fprintln(os.Stderr, "closing client:", err)
		}
	}()
	req := &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))}
	if async {
		req.Config = &a2a.SendMessageConfig{ReturnImmediately: true}
	}
	res, err := client.SendMessage(ctx, req)
	if err != nil {
		return "", err
	}
	switch r := res.(type) {
	case *a2a.Message:
		return partsText(r.Parts), nil
	case *a2a.Task:
		var parts []*a2a.Part
		for _, art := range r.Artifacts {
			parts = append(parts, art.Parts...)
		}
		if len(parts) == 0 && r.Status.Message != nil {
			parts = r.Status.Message.Parts
		}
		return fmt.Sprintf("task %s %s: %s", r.ID, r.Status.State, partsText(parts)), nil
	}
	return "", fmt.Errorf("unexpected result %T", res)
}

// httpClient honors A2ACLI_UNIX_SOCKET=<path> like the a2a CLI: every
// request goes through the socket.
func httpClient() *http.Client {
	path := os.Getenv("A2ACLI_UNIX_SOCKET")
	if path == "" {
		return http.DefaultClient
	}
	var d net.Dialer
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return d.DialContext(ctx, "unix", path)
	}}}
}

func partsText(parts []*a2a.Part) string {
	var out []string
	for _, p := range parts {
		if t := p.Text(); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "")
}

// fetch sends GET url and returns the status and up to 1 KiB of the body.
func fetch(url string) string {
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		return "fetch error: " + err.Error()
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "closing the body:", err)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if err != nil {
		return "fetch error: " + err.Error()
	}
	return fmt.Sprintf("fetch %d %s", resp.StatusCode, body)
}

// postJSON sends POST <url> with <json> body (split on the first space) and
// returns the status and up to 4 KiB of the body.
func postJSON(arg string) string {
	rawURL, bodyText, ok := strings.Cut(arg, " ")
	if !ok {
		return "post error: want <url> <json>"
	}
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.Post(rawURL, "application/json", strings.NewReader(bodyText))
	if err != nil {
		return "post error: " + err.Error()
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "closing the body:", err)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return "post error: " + err.Error()
	}
	return fmt.Sprintf("post %d %s", resp.StatusCode, body)
}
