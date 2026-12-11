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

// Package agentdir manages the .a2a directory of an agent server: the agent
// definition in config.yaml, which can be committed, and the state directory
// with the database, secrets, network identity and harness home, which never is.
package agentdir

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-serve/internal/agenterr"
	"github.com/a2aproject/a2a-serve/internal/clierr"
	"github.com/a2aproject/a2a-serve/internal/fsutil"
	"github.com/a2aproject/a2a-serve/internal/netinstall"
	"github.com/a2aproject/a2a-serve/internal/projectfiles"
	"github.com/a2aproject/a2a-serve/internal/sandboxrt"
)

// Name is the name of the directory which marks an agent.
const Name = projectfiles.AgentDir

// RestorePrefix starts the names of the directories next to .a2a that
// `backup restore` extracts a snapshot into. Until the restore renames one
// to .a2a, it holds the agent's secrets.
const RestorePrefix = projectfiles.RestorePrefix

// ErrNotFound is returned by [Find] when no agent directory is found.
var ErrNotFound error = clierr.NoAgent(&notFoundError{msg: "no .a2a directory found here or in any parent directory; start an agent with `a2a-serve start <agent>` or pass --dir"})

// NotFoundIn returns an error, matching [ErrNotFound], for a root without
// an agent.
func NotFoundIn(root string) error {
	d := Dir{Root: root}
	if d.HasRelay() {
		return relayNotAgent(root)
	}
	if d.HasServerState() {
		return missingConfig(d)
	}
	return clierr.NoAgent(&notFoundError{msg: root + " has no .a2a/config.yaml; start an agent there with `a2a-serve start <agent>`"})
}

// NotFoundWith returns an error, matching [ErrNotFound], with the message
// msg, for a command that says its own way to create the agent.
func NotFoundWith(msg string) error {
	return clierr.NoAgent(&notFoundError{msg: msg})
}

// relayNotAgent returns an error, matching [ErrNotFound], for a root that
// holds a relay.
func relayNotAgent(root string) error {
	return clierr.NoAgent(&notFoundError{msg: root + " has a relay (.a2a/relay.yaml) and no agent; manage the relay with `a2a-serve relay` commands, or pass --dir with an agent directory"})
}

// missingConfig returns an error, matching [ErrNotFound], for an agent
// whose config.yaml is gone but whose server left its state.
func missingConfig(d Dir) error {
	return clierr.NoAgent(&notFoundError{msg: d.ConfigPath() + " is missing; create it again with `a2a-serve start <agent>` in " + d.Root})
}

type notFoundError struct{ msg string }

func (e *notFoundError) Error() string { return e.msg }

func (e *notFoundError) Is(target error) bool { return target == ErrNotFound }

// Dir is the .a2a directory of one agent.
type Dir struct {
	// Root is the directory which holds .a2a, the default workspace.
	Root string
}

// Open returns the agent directory rooted at root without checking that it exists.
func Open(root string) (Dir, error) {
	root, err := expandHome(root)
	if err != nil {
		return Dir{}, err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return Dir{}, err
	}
	return Dir{Root: abs}, nil
}

// Find walks up from start to the first directory holding .a2a/config.yaml,
// the way git finds a repository. The walk stops at a relay directory.
func Find(start string) (Dir, error) {
	return find(start, Dir.Exists, true)
}

// FindEnclosing is [Find] that walks past the agents whose config.yaml is
// gone, for the checks that refuse to create an agent inside another one.
func FindEnclosing(start string) (Dir, error) {
	return find(start, Dir.Exists, false)
}

// FindWithState is [Find] that also stops at an agent whose config.yaml is
// gone but whose server left its state, so that the server can still be
// found and stopped.
func FindWithState(start string) (Dir, error) {
	return find(start, func(d Dir) bool { return d.Exists() || d.HasServerState() }, true)
}

// find walks up from start to the first directory that match accepts. With
// stopAtStale, it stops at an agent whose config.yaml is gone.
func find(start string, match func(Dir) bool, stopAtStale bool) (Dir, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return Dir{}, err
	}
	for {
		d := Dir{Root: dir}
		if match(d) {
			return d, nil
		}
		if d.HasRelay() {
			return Dir{}, relayNotAgent(dir)
		}
		// An outer agent isn't the one meant here.
		if stopAtStale && d.HasServerState() {
			return Dir{}, missingConfig(d)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Dir{}, ErrNotFound
		}
		dir = parent
	}
}

const configFile = "config.yaml"

// RelayConfigFile is the file in .a2a which marks a relay directory. A
// directory holds an agent or a relay, so relay secrets stay out of agent
// backups.
const RelayConfigFile = "relay.yaml"

// ErrRelayDir is returned when an agent would be created in a relay directory.
var ErrRelayDir = agenterr.Invalid(errors.New("this directory has a relay (.a2a/relay.yaml); start the agent in another directory"))

// HasRelay reports whether the directory holds a relay.
func (d Dir) HasRelay() bool {
	_, err := os.Stat(filepath.Join(d.Path(), RelayConfigFile))
	return err == nil
}

// Path returns the .a2a directory.
func (d Dir) Path() string { return filepath.Join(d.Root, Name) }

// ConfigPath returns the path of config.yaml.
func (d Dir) ConfigPath() string { return filepath.Join(d.Path(), configFile) }

// ConfigDraftPath returns the path of the last edit of config.yaml that
// `config edit` rejected.
func (d Dir) ConfigDraftPath() string { return filepath.Join(d.StateDir(), "config-draft.yaml") }

// ConfigDraftBasePath returns the path of the content of config.yaml that
// the draft at [Dir.ConfigDraftPath] started from.
func (d Dir) ConfigDraftBasePath() string {
	return filepath.Join(d.StateDir(), "config-draft-base.yaml")
}

// StateDir returns the directory which is never committed.
func (d Dir) StateDir() string { return filepath.Join(d.Path(), "state") }

// DBPath returns the path of the SQLite database.
func (d Dir) DBPath() string { return filepath.Join(d.StateDir(), "server.db") }

// SecretsPath returns the path of the secrets file.
func (d Dir) SecretsPath() string { return filepath.Join(d.StateDir(), "secrets") }

// TSNetDir returns the directory of the Tailscale node identity.
func (d Dir) TSNetDir() string { return filepath.Join(d.StateDir(), "tsnet") }

// AgentMeshDir returns the directory of the agent's identity on an Agent
// Mesh relay.
func (d Dir) AgentMeshDir() string { return d.NetworkStateDir(NetworkAgentMesh) }

// NetworkStateDir returns the directory of the agent's identity on the
// network of the provider name: state/<name> for the well-known providers,
// whose names are reserved, and state/network-<name> for others.
func (d Dir) NetworkStateDir(name string) string {
	if !netinstall.IsWellKnown(name) {
		name = "network-" + name
	}
	return filepath.Join(d.StateDir(), name)
}

// HomeDir returns the harness home, mounted at /home/agent in a container.
func (d Dir) HomeDir() string { return filepath.Join(d.StateDir(), "home") }

// RunDir holds what the server's processes write while they run and the
// sandbox must not see. It is never mounted into a container.
func (d Dir) RunDir() string { return filepath.Join(d.StateDir(), "run") }

// EnvFilesDir holds the env files of the containers, which carry their
// secrets. The server empties it at start, since a container that was
// killed leaves its file behind.
func (d Dir) EnvFilesDir() string { return filepath.Join(d.RunDir(), "env") }

// GuestHomeDir is the home of the separate agent process of guests. It
// keeps the name it had before guests were called guests.
func (d Dir) GuestHomeDir() string { return filepath.Join(d.StateDir(), "home-anonymous") }

// UserHomesDir holds the homes of the agent processes of members, one per
// member.
func (d Dir) UserHomesDir() string { return filepath.Join(d.StateDir(), "homes") }

// UserHomeDir is the home of the agent process of the member with the
// principal ID id.
func (d Dir) UserHomeDir(id string) string {
	return filepath.Join(d.UserHomesDir(), UserKey(id))
}

// WorkspacesDir holds the private workspaces of the agent containers whose
// sandbox gives them their own storage, one directory each: owner,
// anonymous for guests, or the [UserKey] of a member. Backups leave it out.
func (d Dir) WorkspacesDir() string { return filepath.Join(d.StateDir(), "workspaces") }

// UserWorkspacesDir holds the private workspaces of the agent container of
// the user with the principal ID id.
func (d Dir) UserWorkspacesDir(id string) string {
	return filepath.Join(d.WorkspacesDir(), UserKey(id))
}

// CallerName names the agent process that the member id, another agent,
// runs for one of its callers, in paths and container names. caller is the
// part of the process's agent key that names the caller.
func CallerName(id, caller string) string { return UserKey(id) + "-" + caller }

// CallerHomeDir is the home of the agent process that the member id runs
// for caller.
func (d Dir) CallerHomeDir(id, caller string) string {
	return filepath.Join(d.UserHomesDir(), CallerName(id, caller))
}

// CallerHomeDirs returns the homes of the agent processes that the member
// id runs for its callers.
func (d Dir) CallerHomeDirs(id string) ([]string, error) {
	return filepath.Glob(filepath.Join(d.UserHomesDir(), CallerName(id, "*")))
}

// CallerWorkspacesDirs returns the private workspaces of the agent
// containers that the member id runs for its callers.
func (d Dir) CallerWorkspacesDirs(id string) ([]string, error) {
	return filepath.Glob(filepath.Join(d.WorkspacesDir(), CallerName(id, "*")))
}

// RemoveCallerHome deletes the home and the private workspaces of the agent
// process that the member id runs for caller.
func (d Dir) RemoveCallerHome(id, caller string) error {
	return errors.Join(fsutil.RemoveAll(d.CallerHomeDir(id, caller)), fsutil.RemoveAll(filepath.Join(d.WorkspacesDir(), CallerName(id, caller))))
}

// RemoveUserHome deletes the homes and the private workspaces of the agent
// processes of the user with the principal ID id, if there are any.
func (d Dir) RemoveUserHome(id string) error {
	homes, herr := d.CallerHomeDirs(id)
	workspaces, werr := d.CallerWorkspacesDirs(id)
	errs := []error{herr, werr}
	for _, dir := range append(append(homes, workspaces...), d.UserHomeDir(id), d.UserWorkspacesDir(id)) {
		errs = append(errs, fsutil.RemoveAll(dir))
	}
	return errors.Join(errs...)
}

// UserKey is a short stable name of the principal ID id, for paths and
// container names.
func UserKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:16]
}

// LogPath returns the path of the server log.
func (d Dir) LogPath() string { return filepath.Join(d.StateDir(), "server.log") }

// MCPMaskPath is the file with no MCP servers which a sandbox mounts over
// the workspace's .mcp.json.
func (d Dir) MCPMaskPath() string { return filepath.Join(d.StateDir(), "mcp-mask.json") }

// ConfigMaskPath is the empty configuration file which a sandbox mounts
// over the agent's own configuration files in the workspace.
func (d Dir) ConfigMaskPath() string { return filepath.Join(d.StateDir(), "config-mask.json") }

// PoliciesDir holds the folders of the settings that the agent processes
// in containers can't override: the owner's, and those of members and
// guests, whose homes are locked.
func (d Dir) PoliciesDir() string { return filepath.Join(d.StateDir(), "policy") }

// RecipeLockPath returns the path of the record of the recipe the agent
// was created from.
func (d Dir) RecipeLockPath() string { return filepath.Join(d.Path(), RecipeLockFile) }

// RecipeLockFile is the name of the recipe lock in the agent directory.
const RecipeLockFile = "recipe.lock"

// LockPath returns the path of the file the running server holds locked.
func (d Dir) LockPath() string { return filepath.Join(d.StateDir(), "server.lock") }

// PIDPath returns the path of the file holding the PID of the running server.
func (d Dir) PIDPath() string { return filepath.Join(d.StateDir(), "server.pid") }

// ServerPID returns the PID in the PID file, which a server writes once it
// holds the lock. It returns 0 when the file holds no PID.
func (d Dir) ServerPID() (int, error) {
	data, err := os.ReadFile(d.PIDPath())
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, nil
	}
	return pid, nil
}

// RunningLabel names a running server by name and, when pid is known, its PID.
func RunningLabel(name string, pid int) string {
	if pid <= 0 {
		return name
	}
	return fmt.Sprintf("%s (pid %d)", name, pid)
}

// AlreadyRunning returns the error of a start while a server holds the
// lock. It names the server's PID when the PID file holds one.
func (d Dir) AlreadyRunning() error {
	pid, err := d.ServerPID()
	if err != nil {
		pid = 0
	}
	return &AlreadyRunningError{PID: pid, Root: d.Root}
}

// AlreadyRunningError is the error of a server that can't start since
// another server of the agent directory holds its lock.
type AlreadyRunningError struct {
	// PID is the PID of the running server, or zero when it's unknown.
	PID  int
	Root string
}

func (e *AlreadyRunningError) Error() string {
	return fmt.Sprintf("%s is already running in %s (a2a-serve status)", RunningLabel("the server", e.PID), e.Root)
}

// Lock takes the lock the running server holds, and returns the function
// that releases it. It returns [fsutil.ErrLocked] while another process
// holds it. It removes the PID file and the control socket record that a
// crashed server left behind, so that a holder other than the server isn't
// taken for a starting server, nor a starting server for one that serves.
func (d Dir) Lock() (release func() error, err error) {
	release, err = fsutil.TryLock(d.LockPath())
	if err != nil {
		return nil, err
	}
	if err := os.Remove(d.PIDPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(fmt.Errorf("removing a stale PID file: %w", err), release())
	}
	if err := d.RemoveControlRecord(); err != nil {
		return nil, errors.Join(fmt.Errorf("removing a stale control socket record: %w", err), release())
	}
	return release, nil
}

// ProbeWait is how long [Dir.LockWithin] waits out a command that holds the
// lock to check that no server runs.
const ProbeWait = 2 * time.Second

// LockWithin is [Dir.Lock] retried for up to wait while a command holds
// the lock to check that no server runs, so that such a check doesn't make
// a starting server fail. A server writes its PID file once it holds the
// lock, and a lock held with a PID file fails at once.
func (d Dir) LockWithin(wait time.Duration) (release func() error, err error) {
	deadline := time.Now().Add(wait)
	for {
		release, err = d.Lock()
		if !errors.Is(err, fsutil.ErrLocked) || time.Now().After(deadline) {
			return release, err
		}
		if _, statErr := os.Stat(d.PIDPath()); statErr == nil {
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// maxSocketPath stays under the sun_path limit of Linux (108) and macOS (104).
const maxSocketPath = 100

// SocketPath returns the path of the control socket. It is state/server.sock
// unless that path is too long for a Unix socket, in which case it is a path
// in the runtime directory derived from the agent directory.
func (d Dir) SocketPath() string {
	return SocketPath(filepath.Join(d.StateDir(), "server.sock"), "a2a-"+d.ID()+".sock")
}

// SocketPath returns the socket path p, or the file name in the runtime
// directory when p is too long for a Unix socket.
func SocketPath(p, name string) string {
	if len(p) <= maxSocketPath {
		return p
	}
	return filepath.Join(runtimeDir(), name)
}

func runtimeDir() string {
	if base := os.Getenv("XDG_RUNTIME_DIR"); base != "" {
		return base
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("a2a-%d", os.Getuid()))
}

// ControlRecordPath returns the path of the file in which the running
// server records its control socket.
func (d Dir) ControlRecordPath() string { return filepath.Join(d.StateDir(), "control.json") }

// controlRecord is the control socket a server serves.
type controlRecord struct {
	PID    int    `json:"pid"`
	Socket string `json:"socket"`
}

// RecordControlSocket records path as the control socket that this process
// serves, so that clients find it whatever their environment.
func (d Dir) RecordControlSocket(path string) error {
	data, err := json.Marshal(controlRecord{PID: os.Getpid(), Socket: path})
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(d.ControlRecordPath(), data, 0o600)
}

// RemoveControlRecord removes the record of the control socket.
func (d Dir) RemoveControlRecord() error {
	if err := os.Remove(d.ControlRecordPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ControlSocketPath returns the control socket that the server recorded, or
// [Dir.SocketPath] when none did.
func (d Dir) ControlSocketPath() string {
	if rec, ok := d.controlRecord(); ok {
		return rec.Socket
	}
	return d.SocketPath()
}

// RecordedServer returns the PID of the server that holds the lock of d and
// recorded its control socket, which a server does once it serves it and
// undoes before it stops serving it. A caller that can't reach the socket
// of such a server knows that the socket is gone.
func (d Dir) RecordedServer() (int, bool) {
	rec, ok := d.controlRecord()
	if !ok {
		return 0, false
	}
	pid, err := d.ServerPID()
	if err != nil || pid != rec.PID {
		return 0, false
	}
	release, err := d.Lock()
	if err == nil {
		if err := release(); err != nil {
			return 0, false
		}
	}
	if !errors.Is(err, fsutil.ErrLocked) {
		return 0, false
	}
	return pid, true
}

func (d Dir) controlRecord() (controlRecord, bool) {
	var rec controlRecord
	data, err := os.ReadFile(d.ControlRecordPath())
	if err != nil {
		return rec, false
	}
	if err := json.Unmarshal(data, &rec); err != nil || rec.PID <= 0 || !filepath.IsAbs(rec.Socket) {
		return rec, false
	}
	return rec, true
}

// HarnessSocketIDLen is the length of the names of the directories in
// [Dir.HarnessSocketDir].
const HarnessSocketIDLen = sandboxrt.SocketIDLen

// HarnessSocketDir returns the directory that holds a directory per agent
// process, of [HarnessSocketIDLen] characters, with the a2a.sock through
// which the process reaches the server, and one per container with its
// egress.sock. Like the control socket, it moves
// to the runtime directory when the path is too long for a Unix socket.
func (d Dir) HarnessSocketDir() string {
	p := filepath.Join(d.StateDir(), "harness")
	// egress.sock is the longest socket name in it.
	if len(p)+1+HarnessSocketIDLen+len("/egress.sock") <= maxSocketPath {
		return p
	}
	return filepath.Join(runtimeDir(), "a2a-"+d.ID()+"-harness")
}

// ID is a short stable identifier of the agent directory, used in container
// and service names. It is the ID stored when the state directory was
// created, which another spelling of the same root, such as through a
// symlink, shares. A copy of the directory, or an agent created before IDs
// were stored, gets the hash of its root.
func (d Dir) ID() string {
	if id, ok := d.storedID(); ok {
		return id
	}
	return hashID(d.Root)
}

// idRecord is the ID of an agent and the root it was created at.
type idRecord struct {
	ID   string `json:"id"`
	Root string `json:"root"`
}

func (d Dir) idPath() string { return filepath.Join(d.StateDir(), "id.json") }

func (d Dir) storedID() (string, bool) {
	data, err := os.ReadFile(d.idPath())
	if err != nil {
		return "", false
	}
	var rec idRecord
	if err := json.Unmarshal(data, &rec); err != nil || !validID(rec.ID) || !filepath.IsAbs(rec.Root) {
		return "", false
	}
	if rec.Root == d.Root {
		return rec.ID, true
	}
	created, err := os.Stat(rec.Root)
	if err != nil {
		return "", false
	}
	root, err := os.Stat(d.Root)
	if err != nil || !os.SameFile(created, root) {
		return "", false
	}
	return rec.ID, true
}

// writeID stores the ID of the agent, the hash of its root.
func (d Dir) writeID() error {
	data, err := json.Marshal(idRecord{ID: hashID(d.Root), Root: d.Root})
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(d.idPath(), data, 0o600)
}

func hashID(root string) string {
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:])[:idLen]
}

const idLen = 10

func validID(id string) bool {
	if len(id) != idLen {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && strings.ToLower(id) == id
}

// ServiceName is the name of the agent's background service.
func (d Dir) ServiceName() string { return "a2a-" + d.ID() }

// Init creates the .a2a and state directories and the .gitignore which keeps
// state out of version control. The state directory, the harness home and the run
// directories must be real directories, since a cloned repository could ship them as
// symlinks.
func (d Dir) Init() error {
	if d.HasRelay() {
		return ErrRelayDir
	}
	if err := d.mkdirState(); err != nil {
		return err
	}
	for _, dir := range []string{d.HomeDir(), d.RunDir(), d.EnvFilesDir()} {
		if err := fsutil.MkdirReal(dir); err != nil {
			return err
		}
	}
	return WriteGitignore(d.Path())
}

// mkdirState creates the .a2a and state directories, and refuses a state
// directory that another user owns or that others can open. It stores the
// agent's ID in a state directory it creates. Call it before the first write
// to the state directory.
func (d Dir) mkdirState() error {
	if err := os.MkdirAll(d.Path(), 0o700); err != nil {
		return err
	}
	_, err := os.Lstat(d.StateDir())
	created := errors.Is(err, os.ErrNotExist)
	if err := fsutil.MkdirOwned(d.StateDir()); err != nil {
		return err
	}
	if !created {
		return nil
	}
	return d.writeID()
}

// Gitignore is the content of the .gitignore of an .a2a directory.
const Gitignore = "state/\n"

// WriteGitignore writes the .gitignore which keeps state out of version
// control into dir, an .a2a directory, unless dir has one. It leaves a
// symlink in its place alone, even one to a missing file.
func WriteGitignore(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, ".gitignore"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := f.WriteString(Gitignore); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}

// Exists reports whether the agent has a config.yaml.
func (d Dir) Exists() bool {
	_, err := os.Stat(d.ConfigPath())
	return err == nil
}

// HasServerState reports whether a server ran in d, which leaves the file
// of its lock behind.
func (d Dir) HasServerState() bool {
	_, err := os.Stat(d.LockPath())
	return err == nil
}

// NameOrDefault returns the name in config.yaml, or [Dir.DefaultName] if
// config.yaml has none or doesn't parse.
func (d Dir) NameOrDefault() string {
	if cfg, err := d.ReadConfig(); err == nil && cfg.Name != "" {
		return cfg.Name
	}
	return d.DefaultName()
}

// DefaultName derives an agent name from the root directory name.
func (d Dir) DefaultName() string {
	return SanitizeName(filepath.Base(d.Root))
}

// SanitizeName turns s into a lowercase DNS label, usable as a tailnet
// hostname and in container names.
func SanitizeName(s string) string {
	out := labelOf(s)
	if len(out) > maxNameLen {
		out = strings.TrimSuffix(out[:maxNameLen], "-")
	}
	if out == "" {
		return "agent"
	}
	return out
}

// maxNameLen is the length of a DNS label, which a name is.
const maxNameLen = 63

// labelOf returns s in lowercase letters, digits and single dashes, of
// any length.
func labelOf(s string) string {
	var sb strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			sb.WriteRune(r)
			dash = false
		case !dash && sb.Len() > 0:
			sb.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(sb.String(), "-")
}

// NameNote returns a note for the name given, which [SanitizeName] changes
// in a way users may not expect: a name without letters or digits, which
// becomes "agent", or one cut to the 63 characters a name can have. It
// returns "" otherwise.
func NameNote(given string) string {
	label := labelOf(given)
	switch {
	case given != "" && label == "":
		return fmt.Sprintf("the name %q has no letters a-z or digits, so the agent is called %q; pick another with `a2a-serve config set --name <name>`", given, SanitizeName(given))
	case len(label) > maxNameLen:
		return fmt.Sprintf("the name is cut to %d characters, so the agent is called %q", maxNameLen, SanitizeName(given))
	}
	return ""
}
