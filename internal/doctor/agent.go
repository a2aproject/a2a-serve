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

package doctor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a2aproject/a2a-serve/internal/agentcfg"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agenterr"
	"github.com/a2aproject/a2a-serve/internal/agentmesh"
	"github.com/a2aproject/a2a-serve/internal/backup"
	"github.com/a2aproject/a2a-serve/internal/controlapi"
	"github.com/a2aproject/a2a-serve/internal/netinstall"
	"github.com/a2aproject/a2a-serve/internal/network"
	"github.com/a2aproject/a2a-serve/internal/project"
	"github.com/a2aproject/a2a-serve/internal/projectfiles"
	"github.com/a2aproject/a2a-serve/internal/service"
)

const (
	fixRestart = "a2a-serve restart"
	fixEdit    = "a2a-serve config edit"
)

// agentChecks checks the agent's config, secrets, mounts, state, server
// and service. It returns the config when it could be read.
func agentChecks(ctx context.Context, env Env, d agentdir.Dir, online bool) ([]Result, *agentdir.Config) {
	group := fmt.Sprintf("Agent (%s)", d.Root)
	var results []Result
	cfg, err := d.ReadConfig()
	switch {
	case errors.Is(err, agentdir.ErrNotFound):
		results = append(results, Result{ID: "config", Status: StatusFail, Message: d.ConfigPath() + " is missing; its port and settings are lost with it", Fix: "a2a-serve start <agent>"})
	case err != nil:
		results = append(results, Result{ID: "config", Status: StatusFail, Message: err.Error(), Fix: fixEdit})
	default:
		group = fmt.Sprintf("Agent %s (%s)", cfg.Name, d.Root)
		results = append(results, checkConfig(cfg)...)
		results = append(results, checkModel(cfg)...)
		if r, ok := checkConfigKeys(d); ok {
			results = append(results, r)
		}
		results = append(results, checkUnknownKeys(d)...)
		secrets, err := d.LoadSecrets()
		if err != nil {
			results = append(results, Result{ID: "secrets", Status: StatusFail, Message: err.Error(), Fix: fixEdit})
		} else {
			results = append(results, checkSecrets(cfg, secrets)...)
			results = append(results, checkMCP(d, cfg, secrets)...)
			if r, ok := checkVoice(ctx, cfg, secrets, online); ok {
				results = append(results, r)
			}
		}
		results = append(results, checkMounts(d, cfg)...)
		results = append(results, checkRelay(ctx, env, cfg, online)...)
		if r, ok := checkRelayInvite(env, d, cfg); ok {
			results = append(results, r)
		}
		if r, ok := checkBackupCLI(env, cfg); ok {
			results = append(results, r)
		}
	}
	state, stateOpen := checkState(d.StateDir(), d.SecretsPath())
	if stateOpen {
		results = append(results, state)
	}
	if r, ok := checkLeftoverRestores(d); ok {
		results = append(results, r)
	}
	if cfg != nil {
		// The control client doesn't trust a socket in a state directory
		// others can read, so the server can't be checked until it's fixed.
		if !stateOpen {
			results = append(results, checkServer(ctx, env, d, cfg)...)
		}
		if r, ok := checkService(env, d); ok {
			results = append(results, r)
		}
	}
	for i := range results {
		results[i].Group = group
	}
	return results, cfg
}

func checkConfig(cfg *agentdir.Config) []Result {
	err := cfg.Validate()
	if err == nil {
		return []Result{{ID: "config", Status: StatusOK, Message: "config valid"}}
	}
	var results []Result
	for _, e := range unjoin(err) {
		results = append(results, Result{ID: "config", Status: StatusFail, Message: e.Error(), Fix: fixEdit})
	}
	return results
}

// checkModel warns about a model setting that leaves the agent working with
// another model or without the provider's key, such as in an agent created
// before the server warned about it.
func checkModel(cfg *agentdir.Config) []Result {
	var results []Result
	for _, w := range agentcfg.Warnings(cfg) {
		results = append(results, Result{ID: "model", Status: StatusWarn, Message: w})
	}
	return results
}

// checkConfigKeys warns about the keys of older versions in config.yaml,
// which the fix renames.
func checkConfigKeys(d agentdir.Dir) (Result, bool) {
	data, err := os.ReadFile(d.ConfigPath())
	if err != nil {
		return Result{ID: "config-keys", Status: StatusFail, Message: err.Error()}, true
	}
	keys, err := agentdir.LegacyKeys(data)
	if err != nil || len(keys) == 0 {
		return Result{}, false
	}
	return Result{
		ID:      "config-keys",
		Status:  StatusWarn,
		Message: "config.yaml uses old keys: " + strings.Join(keys, ", "),
		Fix:     fixCommand,
		apply: func() (string, error) {
			if err := d.UpdateConfig(func(*agentdir.Config) error { return nil }); err != nil {
				return "", err
			}
			return "renamed the old keys of " + d.ConfigPath(), nil
		},
	}, true
}

// checkUnknownKeys warns about the keys of config.yaml that the server
// ignores, such as a misspelled setting.
func checkUnknownKeys(d agentdir.Dir) []Result {
	keys, err := d.UnknownConfigKeys()
	if err != nil {
		return nil
	}
	var results []Result
	for _, k := range keys {
		results = append(results, Result{ID: "config-unknown-keys", Status: StatusWarn, Message: k.String(), Fix: fixEdit})
	}
	return results
}

// unjoin returns the errors joined in err, or err itself.
func unjoin(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}

// secretRef is a config value which references a stored secret, what sets
// it, and the command which stores it again.
type secretRef struct{ what, value, fix string }

func secretRefs(cfg *agentdir.Config) []secretRef {
	refs := []secretRef{
		{"telegram token", cfg.MessengerToken(agentdir.MessengerTelegram), "a2a-serve messenger add telegram --token -"},
		{"discord token", cfg.MessengerToken(agentdir.MessengerDiscord), "a2a-serve messenger add discord --token -"},
	}
	if e := cfg.Messengers.Email; e != nil {
		refs = append(refs,
			secretRef{"email password", e.Password, "a2a-serve messenger add email --email-password -"},
			secretRef{"email OAuth client secret", e.OAuthClientSecret, "a2a-serve messenger add email --email-oauth-client-secret -"},
			secretRef{"email OAuth refresh token", e.OAuthRefreshToken, "a2a-serve messenger add email --email-oauth-refresh-token -"},
		)
	}
	refs = append(refs, secretRef{"--google-client-secret", cfg.Auth.GoogleClientSecret, "a2a-serve config set --google-client-secret -"})
	refs = append(refs, secretRef{"--backup-key", cfg.Backup.Key, "a2a-serve config set --backup-key -"})
	refs = append(refs, secretRef{"--voice-key", cfg.Voice.Key, "a2a-serve config set --voice-key -"})
	var out []secretRef
	for _, r := range refs {
		if strings.HasPrefix(r.value, agentdir.SecretPrefix) {
			out = append(out, r)
		}
	}
	return out
}

func checkSecrets(cfg *agentdir.Config, secrets agentdir.Secrets) []Result {
	var results []Result
	for _, name := range cfg.Secrets {
		if secrets[name] == "" {
			results = append(results, Result{
				ID:      "secrets",
				Status:  StatusFail,
				Message: "secret " + name + " not stored",
				Detail:  "the agent gets it as an environment variable",
				Fix:     "a2a-serve config set --secret " + name,
			})
		}
	}
	for _, err := range cfg.ContainerEnvErrors(secrets) {
		fix := fixEdit
		var lb *agentdir.LineBreakError
		if errors.As(err, &lb) && slices.Contains(cfg.Secrets, lb.Name) {
			fix = "a2a-serve config set --secret " + lb.Name
		}
		results = append(results, Result{ID: "secrets", Status: StatusFail, Message: err.Error(), Fix: fix})
	}
	for _, ref := range secretRefs(cfg) {
		name := strings.TrimPrefix(ref.value, agentdir.SecretPrefix)
		if secrets[name] == "" {
			results = append(results, Result{
				ID:      "secrets",
				Status:  StatusFail,
				Message: fmt.Sprintf("secret %s (%s) not stored", name, ref.what),
				Fix:     ref.fix,
			})
		}
	}
	n := len(cfg.Secrets) + len(secretRefs(cfg))
	if len(results) == 0 && n > 0 {
		results = append(results, Result{ID: "secrets", Status: StatusOK, Message: fmt.Sprintf("%d %s stored", n, plural(n, "secret", "secrets"))})
	}
	return results
}

// readsProjectMCP names the agents that start the servers of the project's
// .mcp.json themselves, also those the config turns off.
var readsProjectMCP = map[string]string{"claude": "Claude Code", "copilot": "Copilot"}

// checkMCP reports the MCP servers of the project's .mcp.json which reference
// variables without a value, since the harness doesn't get them, and
// servers the config turns off which .mcp.json doesn't have.
func checkMCP(d agentdir.Dir, cfg *agentdir.Config, secrets agentdir.Secrets) []Result {
	ws, err := d.WorkspaceMount(cfg)
	if err != nil {
		return nil
	}
	servers, err := projectfiles.LoadMCP(ws.Src)
	if err != nil {
		return []Result{{ID: "mcp", Status: StatusFail, Message: err.Error(), Detail: "the agent gets none of the project's MCP servers"}}
	}
	var results []Result
	for _, u := range project.UnknownDisabled(servers, cfg.MCP.Disabled) {
		results = append(results, Result{
			ID:      "mcp",
			Status:  StatusWarn,
			Message: u.String(),
			Fix:     "a2a-serve config unset disable-mcp " + u.Name,
		})
	}
	if len(servers) == 0 {
		return results
	}
	vars := project.Vars(cfg, secrets)
	var off int
	for _, srv := range servers {
		if cfg.MCPDisabled(srv.Name) {
			off++
			continue
		}
		_, missing := srv.Resolve(vars)
		if len(missing) == 0 {
			continue
		}
		fix := make([]string, len(missing))
		for i, name := range missing {
			fix[i] = "--secret " + name
		}
		results = append(results, Result{
			ID:      "mcp",
			Status:  StatusWarn,
			Message: fmt.Sprintf("MCP server %s needs %s", srv.Name, strings.Join(missing, ", ")),
			Detail:  "the agent doesn't get it until they have a value",
			Fix:     "a2a-serve config set " + strings.Join(fix, " "),
		})
	}
	if name, ok := readsProjectMCP[cfg.Harness]; ok && off > 0 && cfg.Sandbox == agentdir.SandboxLocal {
		results = append(results, Result{
			ID:      "mcp",
			Status:  StatusWarn,
			Message: fmt.Sprintf("%s without a sandbox may start the servers of %s that are off", name, projectfiles.MCPFile),
			Detail:  "the docker sandbox hides " + projectfiles.MCPFile + " from the agent",
			Fix:     "a2a-serve config unset sandbox",
		})
	}
	if len(results) > 0 {
		return results
	}
	msg := fmt.Sprintf("%d MCP servers in %s", len(servers), projectfiles.MCPFile)
	if off > 0 {
		msg += fmt.Sprintf(", %d off", off)
	}
	return []Result{{ID: "mcp", Status: StatusOK, Message: msg}}
}

// checkRelay checks the network the agent joins by a network URL: that
// this a2a-serve finds its network provider, and with --online that an
// Agent Mesh relay answers.
func checkRelay(ctx context.Context, env Env, cfg *agentdir.Config, online bool) []Result {
	u := cfg.Network.URL()
	if u == "" {
		return nil
	}
	spec := cfg.Network.ProviderSpec()
	id := networkCheckID(spec)
	if env.FindNetworkProvider != nil {
		_, err := env.FindNetworkProvider(spec)
		switch {
		case errors.Is(err, netinstall.ErrDownload):
			return []Result{{ID: id, Status: StatusOK, Message: fmt.Sprintf("joins %s with the network provider %s, which is downloaded on the next start", u, spec)}}
		case err != nil:
			msg, fix, _ := strings.Cut(err.Error(), "; ")
			return []Result{{ID: id, Status: StatusFail, Message: fmt.Sprintf("can't join %s: %s", u, msg), Fix: fix}}
		}
	}
	if spec != agentdir.NetworkAgentMesh {
		return []Result{{ID: id, Status: StatusOK, Message: fmt.Sprintf("joins %s with the network provider %s", u, spec)}}
	}
	version := Result{ID: id, Status: StatusOK, Message: fmt.Sprintf("joins %s with Agent Mesh %s", u, agentmesh.Version)}
	if !online || env.HTTP == nil {
		return []Result{version}
	}
	return relayOnline(ctx, env.HTTP, u)
}

// networkCheckID is the ID of the checks of the network of the provider
// spec: relay for Agent Mesh, as before network providers.
func networkCheckID(spec string) string {
	if spec == agentdir.NetworkAgentMesh {
		return "relay"
	}
	return "network"
}

// checkRelayInvite reports the token the network refused at the agent's
// last join, which the server recorded.
func checkRelayInvite(env Env, d agentdir.Dir, cfg *agentdir.Config) (Result, bool) {
	spec := cfg.Network.ProviderSpec()
	if spec == "" {
		return Result{}, false
	}
	name := spec
	if netinstall.IsCustom(spec) {
		if env.FindNetworkProvider == nil {
			return Result{}, false
		}
		p, err := env.FindNetworkProvider(spec)
		if err != nil {
			return Result{}, false
		}
		name = p.Name
	}
	id, who := "network-token", "the network refused the agent's token"
	if spec == agentdir.NetworkAgentMesh {
		id, who = "relay-invite", "the relay refused the agent's invite"
	}
	problem, fix, err := network.TokenProblem(d.NetworkStateDir(name))
	if err != nil {
		return Result{ID: id, Status: StatusFail, Message: err.Error()}, true
	}
	if problem == "" {
		return Result{}, false
	}
	return Result{ID: id, Status: StatusFail, Message: who + " at the last start: " + problem, Fix: fix}, true
}

// checkBackupCLI checks that the CLI the backup destination needs is
// installed.
func checkBackupCLI(env Env, cfg *agentdir.Config) (Result, bool) {
	cli := backup.CLI(cfg.Backup.To)
	if cli == "" {
		return Result{}, false
	}
	if _, err := env.LookPath(cli); err != nil {
		return Result{ID: "backup", Status: StatusFail, Message: fmt.Sprintf("backups to %s need the %s CLI, which is not on PATH", cfg.Backup.To, cli),
			Detail: "install it and sign in, so it finds credentials the usual way"}, true
	}
	return Result{ID: "backup", Status: StatusOK, Message: fmt.Sprintf("backups to %s use %s", cfg.Backup.To, cli)}, true
}

// checkMounts reports mounts whose source doesn't exist.
func checkMounts(d agentdir.Dir, cfg *agentdir.Config) []Result {
	mounts, err := d.Mounts(cfg)
	if err != nil {
		return []Result{{ID: "mounts", Status: StatusFail, Message: err.Error(), Fix: fixEdit}}
	}
	var results []Result
	for i, m := range mounts {
		if _, err := os.Stat(m.Src); err == nil {
			continue
		}
		r := Result{ID: "mounts", Status: StatusFail, Message: fmt.Sprintf("mount source %s does not exist", m.Src), Fix: "a2a-serve config unset mount " + m.Dst}
		if i == 0 {
			r.Message = fmt.Sprintf("workspace %s does not exist", m.Src)
			r.Fix = "a2a-serve config set --workspace DIR"
		}
		results = append(results, r)
	}
	return results
}

// checkLeftoverRestores reports the directories an interrupted restore
// left next to .a2a, which hold the agent's secrets in plaintext.
func checkLeftoverRestores(d agentdir.Dir) (Result, bool) {
	dirs, err := backup.LeftoverRestores(d)
	if err != nil {
		return Result{ID: "restore-leftover", Status: StatusWarn, Message: "checking for leftovers of an interrupted restore: " + err.Error()}, true
	}
	if len(dirs) == 0 {
		return Result{}, false
	}
	return Result{
		ID:      "restore-leftover",
		Status:  StatusFail,
		Message: strings.Join(dirs, " and ") + " left by an interrupted `a2a-serve backup restore` holds the agent's secrets in plaintext",
		Fix:     fixCommand,
		apply: func() (string, error) {
			if err := backup.RemoveLeftoverRestores(d); err != nil {
				return "", err
			}
			return "removed " + strings.Join(dirs, " and "), nil
		},
	}, true
}

// checkState reports a state directory or secrets file others can read.
func checkState(stateDir, secrets string) (Result, bool) {
	type target struct {
		path string
		mode os.FileMode
	}
	var open []target
	for _, t := range []target{{stateDir, 0o700}, {secrets, 0o600}} {
		info, err := os.Stat(t.path)
		if err != nil || info.Mode().Perm()&0o077 == 0 {
			continue
		}
		open = append(open, t)
	}
	if len(open) == 0 {
		return Result{}, false
	}
	paths := make([]string, len(open))
	for i, t := range open {
		paths[i] = t.path
	}
	return Result{
		ID:      "state-permissions",
		Status:  StatusFail,
		Message: strings.Join(paths, " and ") + " readable by others",
		Fix:     fixCommand,
		apply: func() (string, error) {
			var done []string
			for _, t := range open {
				msg, err := chmod(t.path, t.mode)()
				if err != nil {
					return strings.Join(done, "; "), err
				}
				done = append(done, msg)
			}
			return strings.Join(done, "; "), nil
		},
	}, true
}

// checkServer checks that the running agent answers on its local URL and
// accepts the owner token of this machine, or, when it isn't running, that
// its port is free.
func checkServer(ctx context.Context, env Env, d agentdir.Dir, cfg *agentdir.Config) []Result {
	st, err := env.Status(ctx, d)
	if errors.Is(err, agenterr.ErrNotRunning) {
		results := []Result{{ID: "running", Status: StatusWarn, Message: "not running", Fix: "a2a-serve start --detach"}}
		if cfg.Port > 0 && !env.PortFree(cfg.Port) {
			results = append(results, Result{
				ID:      "port",
				Status:  StatusFail,
				Message: fmt.Sprintf("port %d is in use by another process", cfg.Port),
				Fix:     "a2a-serve config unset port",
			})
		}
		return results
	}
	if unreachable, ok := errors.AsType[*agenterr.UnreachableError](err); ok {
		return []Result{{ID: "running", Status: StatusFail, Message: unreachable.Error(), Fix: fixRestart}}
	}
	if err != nil {
		return []Result{{ID: "running", Status: StatusFail, Message: "control socket: " + err.Error(), Fix: fixRestart}}
	}
	results := []Result{{ID: "running", Status: StatusOK, Message: fmt.Sprintf("running at %s, pid %d", st.Local, st.PID)}}
	if err := get(ctx, env, st.Local+"/healthz", "", http.StatusOK); err != nil {
		return append(results, Result{ID: "local-url", Status: StatusFail, Message: fmt.Sprintf("%s doesn't answer: %v", st.Local, err), Fix: fixRestart})
	}
	results = append(results, checkOwnerToken(ctx, env, st.Local))
	return append(results, checkNetworks(st)...)
}

// checkNetworks reports the networks that don't reach the running agent,
// once for a relay that serves both its URLs.
func checkNetworks(st *controlapi.Status) []Result {
	var results []Result
	var seen []controlapi.NetworkProblem
	for _, p := range []*controlapi.NetworkProblem{st.PrivateProblem, st.PublicProblem} {
		if p == nil || slices.Contains(seen, *p) {
			continue
		}
		seen = append(seen, *p)
		status := StatusWarn
		if p.State == string(network.HealthRemoved) {
			status = StatusFail
		}
		results = append(results, Result{ID: "network", Status: status, Message: p.Problem, Fix: p.Fix})
	}
	return results
}

func checkOwnerToken(ctx context.Context, env Env, local string) Result {
	r := Result{ID: "owner-token"}
	store := env.Credentials
	c, ok, err := store.Lookup(local)
	if err != nil {
		r.Status, r.Message = StatusFail, err.Error()
		return r
	}
	if !ok {
		r.Status, r.Message, r.Fix = StatusFail, fmt.Sprintf("no owner token for %s in %s", local, store.Path), fixRestart
		r.Detail = "the server saves one when it starts"
		return r
	}
	err = get(ctx, env, local+"/tasks", c.Token, 0)
	if errors.Is(err, errUnauthorized) {
		r.Status, r.Message, r.Fix = StatusFail, fmt.Sprintf("the owner token for %s in %s is rejected", local, store.Path), fixRestart
		return r
	}
	if err != nil {
		r.Status, r.Message, r.Fix = StatusFail, fmt.Sprintf("checking the owner token: %v", err), fixRestart
		return r
	}
	r.Status, r.Message = StatusOK, "owner token accepted"
	return r
}

var errUnauthorized = errors.New("401 Unauthorized")

// get requests url with token, if set, and fails on a 401 or on another
// status than want, unless want is 0.
func get(ctx context.Context, env Env, url, token string, want int) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := env.HTTP.Do(req)
	if err != nil {
		return err
	}
	if err := resp.Body.Close(); err != nil {
		slog.Debug("closing response", "error", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return errUnauthorized
	}
	if want != 0 && resp.StatusCode != want {
		return errors.New(resp.Status)
	}
	return nil
}

// checkService checks that an installed service runs this binary in the
// agent's directory.
func checkService(env Env, d agentdir.Dir) (Result, bool) {
	if env.ServiceUnit == nil {
		return Result{}, false
	}
	r := Result{ID: "service"}
	path, err := env.ServiceUnit(d)
	if err != nil {
		r.Status, r.Message = StatusWarn, "can't check the service: "+err.Error()
		return r, true
	}
	if path == "" {
		return Result{}, false
	}
	unit, err := os.ReadFile(path)
	if err != nil {
		r.Status, r.Message, r.Fix = StatusFail, err.Error(), "a2a-serve start --service"
		return r, true
	}
	exe, err := env.Executable()
	if err != nil {
		r.Status, r.Message = StatusWarn, "can't check the service: "+err.Error()
		return r, true
	}
	content := string(unit)
	runsSelf := strings.Contains(content, exe) || strings.Contains(content, resolve(exe)) || strings.Contains(content, service.StableExecutable(exe, env.LookPath))
	// systemd units separate arguments with spaces, launchd plists put each in a <string>.
	runsStart := strings.Contains(content, " start ") || strings.Contains(content, "<string>start</string>")
	if !runsSelf || !runsStart || !strings.Contains(content, d.Root) {
		r.Status, r.Message, r.Fix = StatusFail, "the service runs another binary, command or directory", "a2a-serve start --service"
		r.Detail = fmt.Sprintf("%s doesn't run %s start --dir %s", path, exe, d.Root)
		return r, true
	}
	r.Status, r.Message = StatusOK, "service "+filepath.Base(path)+" runs this binary"
	return r, true
}

// tailscaleState is the file in which tsnet keeps the node identity.
const tailscaleState = "tailscaled.state"

func networkChecks(d agentdir.Dir, cfg *agentdir.Config) []Result {
	secrets, err := d.LoadSecrets()
	if err != nil {
		return nil
	}
	var results []Result
	n := cfg.Network
	if n.Private == agentdir.NetworkTailscale || n.Public == agentdir.NetworkTailscale {
		r := Result{ID: "tailscale"}
		_, err := os.Stat(filepath.Join(d.TSNetDir(), tailscaleState))
		switch {
		case err == nil:
			r.Status, r.Message = StatusOK, "Tailscale identity present"
		case secrets[agentdir.SecretTailscaleKey] != "":
			r.Status, r.Message = StatusOK, "Tailscale auth key stored"
		default:
			r.Status, r.Message, r.Fix = StatusWarn, "no Tailscale identity yet; the first start prints a login link", "a2a-serve config set --tailscale-authkey -"
		}
		results = append(results, r)
	}
	for i := range results {
		results[i].Group = GroupNetwork
	}
	return results
}

// messengerChecks checks the credentials of the messengers with their services.
func messengerChecks(ctx context.Context, env Env, d agentdir.Dir, cfg *agentdir.Config) []Result {
	secrets, err := d.LoadSecrets()
	if err != nil {
		return nil
	}
	saveSecret := func(name, value string) error {
		return d.LockConfig(func() error { return d.SaveSecrets(agentdir.Secrets{name: value}) })
	}
	var results []Result
	for _, kind := range []string{agentdir.MessengerTelegram, agentdir.MessengerDiscord, agentdir.MessengerEmail} {
		if !cfg.HasMessenger(kind) {
			continue
		}
		what, fix := kind+" bot token", fmt.Sprintf("a2a-serve messenger add %s --token -", kind)
		if kind == agentdir.MessengerEmail {
			what, fix = "email IMAP and SMTP login", "a2a-serve messenger add email --email-password -"
			if cfg.Messengers.Email.OAuthRefreshToken != "" {
				fix = "a2a-serve messenger add email --email-oauth-refresh-token -"
			}
		}
		r := Result{ID: kind}
		if env.ValidateMessenger == nil {
			r.Status, r.Message = StatusSkip, what+" not checked"
			results = append(results, r)
			continue
		}
		if kind != agentdir.MessengerEmail {
			if _, err := secrets.Resolve(cfg.MessengerToken(kind)); err != nil {
				continue
			}
		}
		// Refreshing an OAuth token can rotate the refresh token, which a
		// running agent keeps in memory, so the agent's own state stands in.
		if kind == agentdir.MessengerEmail && cfg.Messengers.Email.OAuthRefreshToken != "" {
			if ms, ok := runningMessenger(ctx, env, d, kind); ok {
				if ms.Error != "" {
					r.Status, r.Message, r.Fix = StatusFail, kind+": "+ms.Error, fix
				} else {
					r.Status, r.Message = StatusOK, what+" valid on the running agent"
				}
				results = append(results, r)
				continue
			}
		}
		if err := env.ValidateMessenger(ctx, cfg, secrets, kind, saveSecret); err != nil {
			r.Status, r.Message, r.Fix = StatusFail, kind+": "+err.Error(), fix
		} else {
			r.Status, r.Message = StatusOK, what+" valid"
		}
		results = append(results, r)
	}
	for i := range results {
		results[i].Group = GroupMessengers
	}
	return results
}

// runningMessenger returns the state of the messenger of kind on the
// running agent, and reports false when the agent doesn't run it.
func runningMessenger(ctx context.Context, env Env, d agentdir.Dir, kind string) (controlapi.MessengerStatus, bool) {
	st, err := env.Status(ctx, d)
	if err != nil {
		return controlapi.MessengerStatus{}, false
	}
	for _, ms := range st.Messengers {
		if ms.Name == kind {
			return ms, true
		}
	}
	return controlapi.MessengerStatus{}, false
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
