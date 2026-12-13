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

// Package agentctl changes the settings of an agent, applying them to the
// running server where it can, and restarts the agent.
package agentctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a2aproject/a2a-serve/internal/agentcfg"
	"github.com/a2aproject/a2a-serve/internal/agentdir"
	"github.com/a2aproject/a2a-serve/internal/agenterr"
	"github.com/a2aproject/a2a-serve/internal/controlapi"
	"github.com/a2aproject/a2a-serve/internal/fsutil"
	"github.com/a2aproject/a2a-serve/internal/project"
	"github.com/a2aproject/a2a-serve/internal/projectfiles"
	"github.com/a2aproject/a2a-serve/internal/toolrules"
)

// Secret actions of a [SecretChange].
const (
	SecretStored  = "stored"
	SecretRotated = "rotated"
	SecretDeleted = "deleted"
)

// SecretChange is a change of a stored secret value.
type SecretChange struct {
	Name   string `json:"name"`
	Action string `json:"action"`
}

// Result describes a change of settings.
type Result struct {
	// Name is the agent's name: the running agent's while it runs, else
	// the saved one.
	Name    string            `json:"name"`
	Path    string            `json:"path"`
	Changes []agentdir.Change `json:"changes"`
	Secrets []SecretChange    `json:"secrets,omitempty"`
	DryRun  bool              `json:"dryRun,omitempty"`
	Created bool              `json:"created,omitempty"`
	Running bool              `json:"running"`
	// PID is the running server's PID.
	PID int `json:"pid,omitempty"`
	// Applied are the settings the running server applied.
	Applied []string `json:"applied,omitempty"`
	// Restart are the settings which wait for a restart of the running server.
	Restart []string `json:"restart,omitempty"`
	// Access is who may call the agent with the saved settings, set when
	// that changed.
	Access *controlapi.Access `json:"access,omitempty"`
	// Warnings are problems of the saved settings that don't stop the agent.
	Warnings []string `json:"warnings,omitempty"`
	// Problems are the problems the saved settings still have, which stop
	// the agent from starting, each with the command that fixes it where
	// one does. A change that adds a problem is refused instead.
	Problems []string `json:"problems,omitempty"`
	// RemovedKeys are the keys an edit of config.yaml removed that the
	// server ignored, by their dotted path.
	RemovedKeys []string `json:"removedKeys,omitempty"`
}

// Empty reports whether nothing changed.
func (r *Result) Empty() bool {
	return len(r.Changes) == 0 && len(r.Secrets) == 0 && len(r.RemovedKeys) == 0
}

// Mutation changes cfg and returns the secrets to store and the names of
// the secrets to delete.
type Mutation func(cfg *agentdir.Config) (store agentdir.Secrets, del []string, err error)

// Step is a write of [ApplyThen] made after config.yaml is saved, such as
// files of the agent's workspace that belong with its settings. It gets
// the saved config.
type Step func(cfg *agentdir.Config) error

// Set merges settings into the agent's config.
func Set(ctx context.Context, d agentdir.Dir, client *controlapi.Client, s agentdir.Settings, dryRun bool) (*Result, error) {
	var warning string
	res, err := Apply(ctx, d, client, func(cfg *agentdir.Config) (agentdir.Secrets, []string, error) {
		warning = retainedAgentSettings(cfg, s)
		old := cfg.Clone()
		store, err := s.Apply(cfg, d)
		return store, agentdir.DroppedSecrets(old, cfg), err
	}, dryRun)
	if res != nil && warning != "" {
		res.Warnings = append(res.Warnings, warning)
	}
	return withNameNote(res, s.Name), err
}

func retainedAgentSettings(cfg *agentdir.Config, s agentdir.Settings) string {
	if cfg.Harness == "" || s.Harness == "" || cfg.Harness == s.Harness {
		return ""
	}
	var kept, commands []string
	for _, field := range []struct {
		name     string
		retained bool
	}{
		{"command", len(cfg.Command) > 0 && s.Command == ""},
		{"model", cfg.Model != "" && s.Model == ""},
		{"image", cfg.Image != "" && s.Image == ""},
	} {
		if field.retained {
			kept = append(kept, field.name)
			commands = append(commands, "`a2a-serve config unset "+field.name+"`")
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return fmt.Sprintf("switching from %s to %s keeps %s; remove them with %s", cfg.Harness, s.Harness, strings.Join(kept, ", "), strings.Join(commands, ", "))
}

// withNameNote adds a warning to res, if set, when the name given was
// normalized in a way users may not expect.
func withNameNote(res *Result, given string) *Result {
	if note := agentdir.NameNote(given); res != nil && note != "" {
		res.Warnings = append(res.Warnings, note)
	}
	return res
}

// Unset removes entries of a list setting, or resets a setting.
func Unset(ctx context.Context, d agentdir.Dir, client *controlapi.Client, setting string, entries []string, dryRun bool) (*Result, error) {
	return Apply(ctx, d, client, func(cfg *agentdir.Config) (agentdir.Secrets, []string, error) {
		del, err := d.Unset(cfg, setting, entries)
		return nil, del, err
	}, dryRun)
}

// errMessengers refuses an edit of config.yaml that changes messengers,
// which `a2a-serve messenger add` checks with the messenger first.
var errMessengers = agenterr.WithHint(errors.New("messengers are changed with a2a-serve messenger add and a2a-serve messenger rm"), agenterr.HintMessengerList, "")

// ErrConfigChanged refuses to save an edit of config.yaml when the file
// changed since the edit read it.
var ErrConfigChanged = errors.New("config.yaml changed")

// Replace replaces the agent's config with data, the content of
// config.yaml as edited by hand, which is saved as it is. Values typed into
// secret settings are stored, and replaced by references in the saved
// file. A name that isn't a lowercase DNS label is normalized, as `config
// set --name` does, in the saved file too. A change of messengers is refused.
// If config.yaml no longer holds base, the content the edit started from,
// nothing is saved and the error is [ErrConfigChanged].
func Replace(ctx context.Context, d agentdir.Dir, client *controlapi.Client, data, base []byte, dryRun bool) (*Result, error) {
	next, err := agentdir.ParseConfig(data)
	if err != nil {
		return nil, &agentdir.SettingsError{Err: agentdir.FileProblems(err)}
	}
	given := next.Name
	if name := agentdir.SanitizeName(next.Name); next.Name != "" && name != next.Name {
		next.Name = name
		if data, err = agentdir.MergeConfig(data, next); err != nil {
			return nil, err
		}
	}
	raw := &rawEdit{data: data, base: base}
	res, err := apply(ctx, d, client, func(cfg *agentdir.Config) (agentdir.Secrets, []string, error) {
		if !raw.unparsed && agentdir.MessengersDiffer(cfg, next) {
			return nil, nil, errMessengers
		}
		store, err := agentdir.StoreSecretValues(cfg, next)
		if err != nil {
			return nil, nil, agentdir.FileProblems(err)
		}
		*cfg = *next
		return store, nil, nil
	}, nil, dryRun, raw)
	return withNameNote(res, given), err
}

// rawEdit is a hand edit of config.yaml: data is saved as it is if the
// file still holds base. unparsed says base isn't YAML, so nothing of it
// is known.
type rawEdit struct {
	data, base []byte
	unparsed   bool
}

// Apply changes the agent's config with mutate, validates the result and
// saves it. A running server applies messengers, the description and
// approval settings at once, through client; the result lists the settings
// which wait for a restart. The directory of a stopped agent stays locked
// against a start while Apply saves. A change that adds a problem to the
// config is a [agentdir.SettingsError] and nothing is saved; the problems
// the config had before and still has are listed in the result.
func Apply(ctx context.Context, d agentdir.Dir, client *controlapi.Client, mutate Mutation, dryRun bool) (*Result, error) {
	return apply(ctx, d, client, mutate, nil, dryRun, nil)
}

// ApplyThen is [Apply], running then after config.yaml is saved and before
// a running server applies the live settings. The directory of a stopped
// agent stays locked while then runs. A dry run skips it.
func ApplyThen(ctx context.Context, d agentdir.Dir, client *controlapi.Client, mutate Mutation, then Step, dryRun bool) (*Result, error) {
	return apply(ctx, d, client, mutate, then, dryRun, nil)
}

// apply is [ApplyThen], saving the hand edit raw as config.yaml if set.
func apply(ctx context.Context, d agentdir.Dir, client *controlapi.Client, mutate Mutation, then Step, dryRun bool, raw *rawEdit) (_ *Result, err error) {
	created := !d.Exists()
	if created {
		if err := CheckEnclosing(ctx, d); err != nil {
			return nil, err
		}
	}
	old, err := d.LoadOrNewConfig()
	var se *agentdir.SettingsError
	if raw != nil && errors.As(err, &se) {
		// An edit repairs a config.yaml that doesn't parse, and is
		// compared against what of it decodes.
		var ok bool
		old, ok = agentdir.PartialConfig(raw.base)
		raw.unparsed, err = !ok, nil
	}
	if err != nil {
		return nil, err
	}
	next := old.Clone()
	store, del, err := mutate(next)
	if err != nil {
		return nil, &agentdir.SettingsError{Err: err}
	}
	stored, err := d.LoadSecrets()
	if err != nil {
		return nil, err
	}
	all := maps.Clone(stored)
	maps.Copy(all, store)
	for _, name := range del {
		delete(all, name)
	}
	problems := d.ConfigProblems(next, all)
	if added := addedProblems(d, problems, old, next, stored, all, created, raw); added != nil {
		if raw != nil {
			added = agentdir.EditProblems(added)
		}
		return nil, &agentdir.SettingsError{Err: added}
	}
	if next.Approvals.OwnerChat != old.Approvals.OwnerChat {
		if err := next.CheckOwnerChat(); err != nil {
			return nil, &agentdir.SettingsError{Err: err}
		}
	}
	if raw != nil && len(store) > 0 {
		// The edited file keeps the references to the stored values.
		if raw.data, err = agentdir.MergeConfig(raw.data, next); err != nil {
			return nil, err
		}
	}
	res := &Result{
		Name: next.Name, Path: d.ConfigPath(), Changes: agentdir.Diff(old, next),
		Secrets: secretChanges(stored, store, del), DryRun: dryRun, Created: created,
		Warnings: slices.Concat(agentcfg.Warnings(next), mcpWarnings(d, old, next), toolRuleWarnings(d, old, next)),
		Problems: agentdir.ProblemTexts(problems),
	}
	if old == nil || old.Sandbox != next.Sandbox || old.Egress.Mode != next.Egress.Mode || !slices.Equal(old.Egress.Allow, next.Egress.Allow) || !slices.Equal(old.Inject, next.Inject) {
		if w := agentcfg.HostEgress(next).Warning; w != "" {
			res.Warnings = append(res.Warnings, w)
		}
	}
	if dryRun {
		return res, nil
	}
	if !created {
		running, release, err := connect(ctx, d, client)
		if err != nil {
			return nil, err
		}
		res.Running = release == nil
		if running != nil {
			res.PID = running.PID
		}
		if release != nil {
			defer func() { err = errors.Join(err, release()) }()
		}
	}
	// A new name waits for a restart, so the running agent has the old one.
	if res.Running && old.Name != "" {
		res.Name = old.Name
	}
	if res.Running {
		if err := applyMessengers(ctx, client, next, store, res); err != nil {
			return nil, err
		}
	}
	if res.Secrets, err = saveConfig(d, mutate, raw, store, created); err != nil {
		return nil, err
	}
	if then != nil {
		if err := then(next); err != nil {
			return nil, err
		}
	}
	if res.Running {
		if err := reload(ctx, client, next, res); err != nil {
			return nil, err
		}
	}
	res.Access = changedAccess(ctx, d, old, next, client, res.Running)
	return res, nil
}

// addedProblems returns the problems of the changed config next, given in
// problems, that refuse the change: those the saved config old doesn't
// have. A new agent has no saved config, so all of them count. An edit
// also counts the problems an edit fixes, so that it reopens until the
// file is valid, and of the machine's problems, such as secrets that
// aren't stored, only those it added. Those of a config.yaml that isn't
// YAML are unknown, so none count.
func addedProblems(d agentdir.Dir, problems error, old, next *agentdir.Config, stored, all agentdir.Secrets, created bool, raw *rawEdit) error {
	switch {
	case created:
		return problems
	case raw == nil:
		return agentdir.AddedProblems(problems, d.ConfigProblems(old, stored))
	case raw.unparsed:
		return agentdir.AddedProblems(problems, d.MachineProblems(next, all))
	}
	return agentdir.AddedProblems(problems, d.MachineProblems(old, stored))
}

// CheckEnclosing refuses to create an agent in d while an agent whose
// directory holds d runs. Its sandbox hides the .a2a directories of the
// agents it holds only from its next start.
func CheckEnclosing(ctx context.Context, d agentdir.Dir) error {
	dir := filepath.Dir(d.Root)
	for {
		outer, err := agentdir.FindEnclosing(dir)
		if errors.Is(err, agentdir.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = controlapi.NewClient(outer).Status(ctx)
		if err == nil || !errors.Is(err, agenterr.ErrNotRunning) {
			return agenterr.Conflictf("%s is inside the agent in %s, which is running, and its sandbox would expose the new agent's secrets; stop it with `a2a-serve stop --dir %s` first", d.Root, outer.Root, outer.Root)
		}
		parent := filepath.Dir(outer.Root)
		if parent == outer.Root {
			return nil
		}
		dir = parent
	}
}

// saveConfig stores the secrets store, saves the hand edit raw as
// config.yaml, or the config on disk with mutate applied, and deletes the
// secrets mutate drops last, so that a failure leaves no reference to a
// deleted secret. It holds the lock of config.yaml throughout, and reads
// the config again under it, so that changes saved since apply read it, by
// other commands or the running server, are kept, or refuse the hand edit
// before anything is saved. mutate runs again on that config, which is
// checked again, and decides the secrets to store and delete; the values
// of store, from its first run, win, since a running server may have them.
// It returns the changes of the secrets it saved.
func saveConfig(d agentdir.Dir, mutate Mutation, raw *rawEdit, store agentdir.Secrets, created bool) (changes []SecretChange, err error) {
	err = d.LockConfig(func() error {
		stored, err := d.LoadSecrets()
		if err != nil {
			return err
		}
		if raw != nil {
			cur, err := os.ReadFile(d.ConfigPath())
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if !bytes.Equal(cur, raw.base) {
				return ErrConfigChanged
			}
			changes = secretChanges(stored, store, nil)
			return saveFiles(d, store, func() error { return fsutil.WriteAtomic(d.ConfigPath(), raw.data, 0o644) }, nil)
		}
		base, err := d.LoadOrNewConfig()
		if err != nil {
			return err
		}
		cfg := base.Clone()
		again, del, err := mutate(cfg)
		if err != nil {
			return &agentdir.SettingsError{Err: err}
		}
		again = maps.Clone(again)
		if again == nil {
			again = agentdir.Secrets{}
		}
		maps.Copy(again, store)
		all := maps.Clone(stored)
		maps.Copy(all, again)
		for _, name := range del {
			delete(all, name)
		}
		problems := d.ConfigProblems(cfg, all)
		if !created {
			problems = agentdir.AddedProblems(problems, d.ConfigProblems(base, stored))
		}
		if problems != nil {
			return &agentdir.SettingsError{Err: problems}
		}
		changes = secretChanges(stored, again, del)
		return saveFiles(d, again, func() error { return d.SaveConfig(cfg) }, del)
	})
	return changes, err
}

// saveFiles stores the secrets store, runs write, and deletes the secrets
// del last.
func saveFiles(d agentdir.Dir, store agentdir.Secrets, write func() error, del []string) error {
	if err := d.SaveSecrets(store); err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	return d.DeleteSecrets(del...)
}

func secretChanges(stored, store agentdir.Secrets, del []string) []SecretChange {
	var out []SecretChange
	for _, name := range slices.Sorted(maps.Keys(store)) {
		switch stored[name] {
		case store[name]:
		case "":
			out = append(out, SecretChange{Name: name, Action: SecretStored})
		default:
			out = append(out, SecretChange{Name: name, Action: SecretRotated})
		}
	}
	for _, name := range del {
		if _, ok := stored[name]; ok {
			out = append(out, SecretChange{Name: name, Action: SecretDeleted})
		}
	}
	return out
}

var messengerKinds = []string{agentdir.MessengerTelegram, agentdir.MessengerDiscord, agentdir.MessengerEmail}

// messengerOf returns the messenger kind a setting configures, or "".
func messengerOf(setting string) string {
	if kind, _, _ := strings.Cut(setting, "-"); slices.Contains(messengerKinds, kind) {
		return kind
	}
	return ""
}

// messengerSecretsOf returns the names of the stored secrets the messenger of
// kind refers to.
func messengerSecretsOf(cfg *agentdir.Config, kind string) []string {
	refs := []string{cfg.MessengerToken(kind)}
	if e := cfg.Messengers.Email; kind == agentdir.MessengerEmail && e != nil {
		refs = []string{e.Password, e.OAuthClientSecret, e.OAuthRefreshToken}
	}
	var out []string
	for _, ref := range refs {
		if name, ok := strings.CutPrefix(ref, agentdir.SecretPrefix); ok && name != "" {
			out = append(out, name)
		}
	}
	return out
}

// applyMessengers adds, replaces or removes the messengers which changed on the
// running server, which checks them first.
func applyMessengers(ctx context.Context, client *controlapi.Client, next *agentdir.Config, store agentdir.Secrets, res *Result) error {
	for _, kind := range messengerKinds {
		var settings []string
		for _, c := range res.Changes {
			if messengerOf(c.Setting) == kind {
				settings = append(settings, c.Setting)
			}
		}
		secrets := messengerSecretsOf(next, kind)
		if slices.ContainsFunc(res.Secrets, func(s SecretChange) bool { return slices.Contains(secrets, s.Name) && s.Action != SecretDeleted }) {
			settings = append(settings, kind)
		}
		if len(settings) == 0 {
			continue
		}
		req := controlapi.MessengerRequestFromConfig(next, kind)
		if req.Token == "" && req.Email == nil {
			if _, err := client.DeleteMessenger(ctx, kind); err != nil {
				return fmt.Errorf("removing %s from the running agent: %w", kind, err)
			}
		} else {
			for _, name := range secrets {
				if store[name] == "" {
					continue
				}
				if req.Secrets == nil {
					req.Secrets = agentdir.Secrets{}
				}
				req.Secrets[name] = store[name]
			}
			if _, err := client.AddMessenger(ctx, req); err != nil {
				return fmt.Errorf("applying %s to the running agent: %w", kind, err)
			}
		}
		res.Applied = appendNew(res.Applied, settings...)
	}
	return nil
}

// reload applies the other live settings, and lists the rest as waiting
// for a restart.
func reload(ctx context.Context, client *controlapi.Client, next *agentdir.Config, res *Result) error {
	var live, restart []string
	for _, c := range res.Changes {
		switch {
		case messengerOf(c.Setting) != "":
		case c.Live:
			live = append(live, c.Setting)
		default:
			restart = append(restart, c.Setting)
		}
	}
	var secret bool
	for _, s := range res.Secrets {
		secret = secret || slices.Contains(next.RestartSecrets(), s.Name)
	}
	if len(live) > 0 && next.Validate() != nil {
		// The server reloads only a config.yaml that validates.
		restart = append(restart, live...)
		live = nil
	}
	if len(live) > 0 {
		_, err := client.ReloadConfig(ctx)
		switch {
		case errors.Is(err, controlapi.ErrUnsupported):
			restart = append(restart, live...)
			live = nil
		case err != nil:
			return err
		}
	}
	// A change waits only while it differs from what the agent runs: a
	// change back to the running value waits for nothing. The server can
	// also keep part of a live setting waiting, such as the grant of a
	// secret it loads at restart. When it can't say, the changes count as
	// waiting, and of the live ones the sandbox settings. Opening the public
	// URL to anyone waits for a public URL that waits.
	checkLive := slices.ContainsFunc(live, func(s string) bool { return agentdir.IsSandboxSetting(s) || s == settingPublicAllowIncoming })
	var waiting map[string]bool
	if len(restart) > 0 || checkLive {
		waiting = runningDiff(ctx, client, next)
	}
	for _, s := range restart {
		if waiting == nil || waiting[s] {
			res.Restart = appendNew(res.Restart, s)
		}
	}
	if secret {
		res.Restart = appendNew(res.Restart, settingSecret)
	}
	for _, s := range live {
		switch {
		// A network provider gets the description only when it joins.
		case s == settingDescription && next.Network.URL() != "":
			res.Restart = appendNew(res.Restart, s)
		case checkLive && (waiting == nil && agentdir.IsSandboxSetting(s) || waiting[s]):
			res.Restart = appendNew(res.Restart, s)
		default:
			res.Applied = appendNew(res.Applied, s)
		}
	}
	return nil
}

// runningDiff returns the settings in which next differs from the config
// of the running agent, or nil if the agent can't say.
func runningDiff(ctx context.Context, client *controlapi.Client, next *agentdir.Config) map[string]bool {
	running, err := client.Config(ctx)
	if err != nil {
		slog.Warn("reading the config of the running agent", "error", err)
		return nil
	}
	out := map[string]bool{}
	for _, c := range agentdir.Diff(running, next) {
		out[c.Setting] = true
	}
	if out["public"] && next.Policy.PublicAllowIncoming == agentdir.AccessAnyone {
		out[settingPublicAllowIncoming] = true
	}
	return out
}

// Settings that reload treats on their own.
const (
	// settingPublicAllowIncoming says who may call on the public URL.
	settingPublicAllowIncoming = "public-allow-incoming"
	settingDescription         = "description"
	// settingSecret stands for stored secrets that wait for a restart.
	settingSecret = "secret"
)

// mcpWarnings returns a warning for each MCP server that next turns off and
// old didn't, which the project's .mcp.json has no server for.
func mcpWarnings(d agentdir.Dir, old, next *agentdir.Config) []string {
	added := slices.DeleteFunc(slices.Clone(next.MCP.Disabled), func(name string) bool { return old.MCPDisabled(name) })
	if len(added) == 0 {
		return nil
	}
	ws, err := d.WorkspaceMount(next)
	if err != nil {
		return nil
	}
	servers, err := projectfiles.LoadMCP(ws.Src)
	if err != nil {
		return nil
	}
	var out []string
	for _, u := range project.UnknownDisabled(servers, added) {
		out = append(out, u.String())
	}
	return out
}

// toolRuleWarnings returns a warning for each tool entry that next adds to
// --allow-tools or --deny-tools and that names an MCP server of the
// project without a tool, so that it matches none of the server's tools.
func toolRuleWarnings(d agentdir.Dir, old, next *agentdir.Config) []string {
	type added struct{ flag, server string }
	var entries []added
	lists := []struct {
		flag      string
		old, next []string
	}{{"--allow-tools", nil, next.Approvals.Allow}, {"--deny-tools", nil, next.Approvals.Deny}}
	if old != nil {
		lists[0].old, lists[1].old = old.Approvals.Allow, old.Approvals.Deny
	}
	for _, l := range lists {
		for _, e := range l.next {
			server, ok := strings.CutPrefix(e, toolrules.PrefixTool)
			if ok && !strings.ContainsAny(server, ".*") && !slices.Contains(l.old, e) {
				entries = append(entries, added{l.flag, server})
			}
		}
	}
	if len(entries) == 0 {
		return nil
	}
	ws, err := d.WorkspaceMount(next)
	if err != nil {
		return nil
	}
	servers, err := projectfiles.LoadMCP(ws.Src)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if slices.ContainsFunc(servers, func(s projectfiles.MCPServer) bool { return s.Name == e.server }) {
			out = append(out, fmt.Sprintf("%s %s%s matches no tool of the MCP server %s; %s%s.* matches all its tools", e.flag, toolrules.PrefixTool, e.server, e.server, toolrules.PrefixTool, e.server))
		}
	}
	return out
}

func appendNew(list []string, items ...string) []string {
	for _, it := range items {
		if !slices.Contains(list, it) {
			list = append(list, it)
		}
	}
	return list
}

// WaitingForRestart returns the settings that wait for a restart of the
// running agent: those of res, the result of a change, and those saved
// before it. A stopped agent applies them on its next start, so none wait.
func WaitingForRestart(ctx context.Context, d agentdir.Dir, client *controlapi.Client, res *Result) ([]string, error) {
	if !res.Running {
		return nil, nil
	}
	pending, running, err := Pending(ctx, d, client)
	if err != nil || !running {
		return nil, err
	}
	return appendNew(slices.Clone(res.Restart), pending...), nil
}

// Pending returns the settings changed in config.yaml since the running
// server started, with "secret" for a secret stored since that it loads
// only at start, and whether it runs.
func Pending(ctx context.Context, d agentdir.Dir, client *controlapi.Client) ([]string, bool, error) {
	running, err := client.Config(ctx)
	if errors.Is(err, agenterr.ErrNotRunning) {
		return nil, false, nil
	}
	if errors.Is(err, controlapi.ErrUnsupported) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	saved, err := d.ReadConfig()
	if err != nil {
		return nil, true, err
	}
	var out []string
	for _, c := range agentdir.Diff(running, saved) {
		out = append(out, c.Setting)
	}
	st, err := client.Status(ctx)
	if err != nil {
		return nil, true, err
	}
	if len(st.PendingSecrets) > 0 {
		out = appendNew(out, settingSecret)
	}
	return out, true, nil
}
