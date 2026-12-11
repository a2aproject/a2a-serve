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

package agentdir

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/shlex"

	"github.com/a2aproject/a2a-serve/internal/agenterr"
	"github.com/a2aproject/a2a-serve/internal/egressrules"
	"github.com/a2aproject/a2a-serve/internal/netinstall"
	"github.com/a2aproject/a2a-serve/internal/shellquote"
	"github.com/a2aproject/a2a-serve/internal/speech"
	"github.com/a2aproject/a2a-serve/internal/toolrules"
)

// placement is the command whose flags change a setting.
type placement int

const (
	// placeCore settings are flags of `start <agent>` and `config set`.
	placeCore placement = iota
	// placeAgent is --agent of `config set`, which `start` takes as its
	// argument.
	placeAgent
	// placeOperational settings are flags of `config set` only.
	placeOperational
	// placeMessenger settings are flags of `messenger add` only.
	placeMessenger
	// placeFile settings have no flag: they are set in config.yaml, and
	// `config unset` resets them.
	placeFile
)

// scope tells who decides a setting.
type scope int

const (
	scopeUnset scope = iota
	// scopeAgent settings define what the agent is, which a recipe sets.
	scopeAgent
	// scopeOwner settings decide where the agent is reachable, who may call
	// it and how it is operated, which only the owner sets.
	scopeOwner
)

// Help sections of the settings flags.
const (
	SectionGeneral   = "General"
	SectionWorkspace = "Workspace"
	SectionSandbox   = "Sandbox"
	SectionNetwork   = "Network"
	SectionAccess    = "Access"
	SectionApprovals = "Approvals"
)

// field is a setting, named by its flag. A scalar has at most one entry.
type field struct {
	access
	flag string
	// path is the dotted key in config.yaml, empty for a stored secret.
	path  string
	usage string
	// def is the value the agent uses when the setting is empty, so that
	// setting it explicitly isn't shown as a change.
	def     string
	section string
	place   placement
	scope   scope
	// live settings are applied by a running server without a restart.
	live bool
	// split says commas also separate the entries of a list flag.
	split bool
	// splitEntry splits a value of a list flag into entries, in place of
	// splitting at every comma.
	splitEntry func(string) []string
	// secret is the name a secret value of the flag is stored under.
	secret string
	// secretOnly settings are kept in the secrets file alone.
	secretOnly bool
	// oldSecrets are names the setting was stored under before, which
	// unsetting it removes too.
	oldSecrets []string
	// values are the completions of the flag.
	values []string
	// unsetTo describes the value of a number setting without an entry,
	// which `config unset` restores.
	unsetTo string
	// key returns the key of an entry, or of an argument naming it.
	key func(string) string
	// show returns how a change lists an entry; nil shows it as it is.
	show func(string) string
	// parse normalizes an entry of the flag before it is merged.
	parse func(d Dir, v string) (string, error)
	// merge replaces the default merge of the flag's entries into cfg.
	merge func(s *Settings, cfg *Config, d Dir, secrets Secrets) error
}

// access reads and writes a setting of a config, and points to the value of
// its flag in [Settings].
type access struct {
	list bool
	get  func(*Config) []string
	// put replaces the entries with what get returns; nil resets the setting.
	put func(*Config, []string)
	// arg points to the flag value: a *string, *int or *[]string.
	arg func(*Settings) any
}

func str(p func(*Config) *string, arg func(*Settings) *string) access {
	return access{
		get: func(c *Config) []string { return nonEmpty(*p(c)) },
		put: func(c *Config, v []string) { *p(c) = first(v) },
		arg: func(s *Settings) any { return arg(s) },
	}
}

func num(p func(*Config) *int, arg func(*Settings) *int) access {
	return access{
		get: func(c *Config) []string {
			if *p(c) == 0 {
				return nil
			}
			return []string{strconv.Itoa(*p(c))}
		},
		put: func(c *Config, v []string) {
			n, err := strconv.Atoi(first(v))
			if err != nil {
				n = 0
			}
			*p(c) = n
		},
		arg: func(s *Settings) any { return arg(s) },
	}
}

func strs(p func(*Config) *[]string, arg func(*Settings) *[]string) access {
	return access{
		list: true,
		get:  func(c *Config) []string { return *p(c) },
		put:  func(c *Config, v []string) { *p(c) = v },
		arg:  func(s *Settings) any { return arg(s) },
	}
}

func email(p func(*EmailConfig) *string, arg func(*EmailSettings) *string) access {
	return access{
		get: func(c *Config) []string {
			if c.Messengers.Email == nil {
				return nil
			}
			return nonEmpty(*p(c.Messengers.Email))
		},
		put: func(c *Config, v []string) {
			if c.Messengers.Email == nil {
				c.Messengers.Email = &EmailConfig{}
			}
			*p(c.Messengers.Email) = first(v)
		},
		arg: func(s *Settings) any {
			if s.Email == nil {
				s.Email = &EmailSettings{}
			}
			return arg(s.Email)
		},
	}
}

func token(kind string, set func(*Config, string), arg func(*Settings) *string) access {
	return access{
		get: func(c *Config) []string { return nonEmpty(c.MessengerToken(kind)) },
		put: func(c *Config, v []string) { set(c, first(v)) },
		arg: func(s *Settings) any { return arg(s) },
	}
}

// storedSecret is a setting kept in the secrets file alone.
func storedSecret(arg func(*Settings) *string) access {
	return access{
		get: func(*Config) []string { return nil },
		put: func(*Config, []string) {},
		arg: func(s *Settings) any { return arg(s) },
	}
}

func nonEmpty(v string) []string {
	if v == "" {
		return nil
	}
	return []string{v}
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

func identity(s string) string { return s }

func mountArgKey(s string) string {
	if strings.Contains(s, ":") {
		return mountKey(s)
	}
	return filepath.Clean(s)
}

func trimSpace(_ Dir, v string) (string, error) { return strings.TrimSpace(v), nil }

// injectProviderValues are the completions of --inject-model-key.
func injectProviderValues() []string {
	var out []string
	for _, p := range egressrules.ProviderNames() {
		out = append(out, p+"=")
	}
	return out
}

func parseEgressRule(_ Dir, v string) (string, error) {
	r, err := egressrules.ParseRule(v)
	if err != nil {
		return "", err
	}
	return r.String(), nil
}

// toolValues are the completions of --allow-tools and --deny-tools.
var toolValues = append(slices.Clone(ToolKinds), toolrules.PrefixTool, toolrules.PrefixCommand)

// splitToolEntries splits a value of --allow-tools or --deny-tools at
// commas, except in a command entry, which takes the rest of the value.
func splitToolEntries(v string) []string {
	var out []string
	for v != "" {
		if strings.HasPrefix(strings.TrimSpace(v), toolrules.PrefixCommand) {
			return append(out, v)
		}
		entry, rest, _ := strings.Cut(v, ",")
		out = append(out, entry)
		v = rest
	}
	return out
}

// toolKey writes a valid entry of --allow-tools or --deny-tools the way it
// is kept. Validation reports invalid entries.
func toolKey(v string) string {
	v = strings.TrimSpace(v)
	e, err := toolrules.Parse(v)
	if err != nil {
		return v
	}
	return e.String()
}

// mergeToolEntries adds the entries of --allow-tools, or of --deny-tools
// if deny, and removes them from the other list, since an entry is in one
// of the two at most.
func mergeToolEntries(deny bool) func(s *Settings, cfg *Config, d Dir, secrets Secrets) error {
	return func(s *Settings, cfg *Config, _ Dir, _ Secrets) error {
		added, mentioned := toolEntries(s.AllowTools), toolEntries(s.DenyTools)
		self, other := &cfg.Approvals.Allow, &cfg.Approvals.Deny
		if deny {
			added, mentioned = mentioned, added
			self, other = other, self
		}
		for _, e := range added {
			if slices.Contains(mentioned, e) {
				return fmt.Errorf("%q is in both --allow-tools and --deny-tools: an entry either allows or denies", e)
			}
		}
		for _, e := range added {
			*self = putKeyed(*self, e, identity)
		}
		*other = slices.DeleteFunc(slices.Clone(*other), func(e string) bool { return slices.Contains(added, e) })
		if len(*other) == 0 {
			*other = nil
		}
		return nil
	}
}

// toolEntries returns the entries of the values of --allow-tools or
// --deny-tools, parsed.
func toolEntries(values []string) []string {
	var out []string
	for _, v := range values {
		for _, e := range splitToolEntries(v) {
			out = append(out, toolKey(e))
		}
	}
	return out
}

// parseVoice checks the speech service of --voice.
func parseVoice(_ Dir, v string) (string, error) {
	v = strings.TrimSpace(v)
	return v, speech.ParseService(v)
}

// mergeVoice sets the speech service of --voice. A key set for another host
// is cleared, unless --voice-key comes with it, so that the key doesn't go
// to a service it wasn't issued for.
func mergeVoice(s *Settings, cfg *Config, d Dir, _ Secrets) error {
	v, err := parseVoice(d, s.Voice)
	if err != nil {
		return fmt.Errorf("--voice: %w", err)
	}
	if s.VoiceKey == "" && speech.Host(v) != speech.Host(cfg.Voice.Service) {
		cfg.Voice.Key = ""
	}
	cfg.Voice.Service = v
	return nil
}

// parseNetwork reads "none" as no provider.
func parseNetwork(_ Dir, v string) (string, error) {
	if v == NetworkNone {
		return "", nil
	}
	return v, nil
}

func parseCommand(_ Dir, v string) (string, error) {
	argv, err := shlex.Split(v)
	if err != nil || len(argv) == 0 {
		return "", fmt.Errorf("invalid command line %q", v)
	}
	return ShellJoin(argv), nil
}

// parseWorkspace returns the spec of a workspace, empty for the directory
// holding .a2a.
func parseWorkspace(d Dir, v string) (string, error) {
	m, err := parseWorkspaceMount(v, "")
	if err != nil {
		return "", err
	}
	if m == (Mount{Src: d.Root, Dst: d.Root}) {
		return "", nil
	}
	return m.String(), nil
}

// parsePath returns v as an absolute path, with ~ expanded.
func parsePath(_ Dir, v string) (string, error) {
	p, err := expandHome(v)
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

func parseMountArg(_ Dir, v string) (string, error) {
	m, err := ParseMount(v)
	if err != nil {
		return "", err
	}
	return m.String(), nil
}

// parseEnvRef reads env:VAR from the environment of the CLI.
func parseEnvRef(_ Dir, v string) (string, error) {
	name, ok := strings.CutPrefix(v, "env:")
	if !ok {
		return v, nil
	}
	if v = os.Getenv(name); v == "" {
		return "", fmt.Errorf("environment variable %s is empty", name)
	}
	return v, nil
}

var fields = []field{
	{
		access: str(func(c *Config) *string { return &c.Harness }, func(s *Settings) *string { return &s.Harness }),
		flag:   "agent", path: "agent", place: placeAgent, scope: scopeAgent, section: SectionGeneral,
		usage:  "Agent: agy, claude, copilot, opencode, or acp with --command",
		values: append(slices.Clone(Harnesses), HarnessACP),
	},
	{
		access: str(func(c *Config) *string { return &c.Name }, func(s *Settings) *string { return &s.Name }),
		flag:   "name", path: "name", scope: scopeOwner, section: SectionGeneral,
		usage: "Agent name, also its tailnet machine name (default: the directory name)",
	},
	{
		access: str(func(c *Config) *string { return &c.Description }, func(s *Settings) *string { return &s.Description }),
		flag:   "description", path: "description", scope: scopeAgent, live: true, section: SectionGeneral,
		usage: "Agent description for its card",
	},
	{
		access: cardSkills(),
		flag:   CardSkillsSetting, path: "card.skills", place: placeFile, scope: scopeAgent, live: true,
		key: cardSkillKey, show: cardSkillKey,
	},
	{
		access: access{
			get: func(c *Config) []string { return nonEmpty(ShellJoin(c.Command)) },
			put: func(c *Config, v []string) { c.Command = shellSplit(first(v)) },
			arg: func(s *Settings) any { return &s.Command },
		},
		flag: "command", path: "command", scope: scopeAgent, section: SectionSandbox, parse: parseCommand,
		usage: "Command line of the agent, as shell `words`, such as \"gemini --experimental-acp\"; replaces its default command",
	},
	{
		access: str(func(c *Config) *string { return &c.Model }, func(s *Settings) *string { return &s.Model }),
		flag:   "model", path: "model", scope: scopeAgent, section: SectionGeneral,
		usage: "Model of the agent, in its own format: provider/model for opencode, such as openrouter/~google/gemini-flash-latest, a Claude model for claude, such as sonnet, a Copilot model for copilot, such as gpt-6.2-sol, or a Gemini model for agy, such as gemini-3.6-flash (default: the agent's)",
	},
	{
		access: str(func(c *Config) *string { return &c.Image }, func(s *Settings) *string { return &s.Image }),
		flag:   "image", path: "image", scope: scopeAgent, section: SectionSandbox,
		usage: "Container image of the agent; only applies to --sandbox docker",
	},
	{
		access: str(func(c *Config) *string { return &c.Sandbox }, func(s *Settings) *string { return &s.Sandbox }),
		flag:   "sandbox", path: "sandbox", scope: scopeAgent, section: SectionSandbox,
		usage:  "Where the agent runs: docker (default), bwrap for bubblewrap on Linux, with the agent and the a2a CLI that this machine has, or local for this machine without isolation",
		values: sandboxes,
		def:    SandboxDocker,
	},
	{
		access: str(func(c *Config) *string { return &c.Workspace }, func(s *Settings) *string { return &s.Workspace }),
		flag:   "workspace", path: "workspace", scope: scopeOwner, section: SectionWorkspace, parse: parseWorkspace,
		usage: "Workspace directory: `src[:ro]`, such as ~/src/app (default: the directory holding .a2a)",
	},
	{
		access: strs(func(c *Config) *[]string { return &c.Mounts }, func(s *Settings) *[]string { return &s.Mounts }),
		flag:   "mount", path: "mounts", scope: scopeAgent, section: SectionWorkspace, key: mountArgKey, parse: parseMountArg,
		usage: "Extra directory to mount: `src[:dst][:ro]`, such as ~/docs:/docs:ro; keyed by dst",
	},
	{
		access: strs(func(c *Config) *[]string { return &c.AllowBroadMounts }, func(s *Settings) *[]string { return &s.AllowBroadMounts }),
		flag:   "allow-broad-mount", path: "allowBroadMounts", scope: scopeOwner, section: SectionWorkspace, key: identity, parse: parsePath,
		usage: "Let the sandbox mount a `path` that is your home directory, / or a directory that holds your home directory; the agent can then read your credentials and the secrets of the agents in it",
	},
	{
		access: strs(func(c *Config) *[]string { return &c.Secrets }, func(s *Settings) *[]string { return &s.Secrets }),
		flag:   "secret", path: "secrets", scope: scopeAgent, section: SectionWorkspace, key: identity, merge: mergeSecrets,
		usage: "Environment variable to pass to the agent, such as an API key: `NAME[=value]`, stored in .a2a/state/secrets outside config.yaml; the agent can read it, unless --inject-header or --inject-model-key adds it; without a value, read from your environment or prompted",
	},
	{
		access: strs(func(c *Config) *[]string { return &c.Env }, func(s *Settings) *[]string { return &s.Env }),
		flag:   "env", path: "env", scope: scopeAgent, section: SectionWorkspace, key: envKey,
		usage: "Extra variable for the agent: `NAME=value`, such as DEBUG=1; keyed by NAME",
	},
	{
		access: num(func(c *Config) *int { return &c.Port }, func(s *Settings) *int { return &s.Port }),
		flag:   "port", path: "port", scope: scopeOwner, section: SectionNetwork, unsetTo: "a free port",
		usage: "Localhost port, 1-65535 (default: a free port, kept across runs)",
	},
	{
		access: str(func(c *Config) *string { return &c.Network.Private }, func(s *Settings) *string { return &s.Private }),
		flag:   "private", path: "network.private", scope: scopeOwner, section: SectionNetwork, parse: parseNetwork,
		usage:  "Private network: tailscale, none, or a network URL, such as an Agent Mesh relay at https://relay.example.com; --network-provider says which provider joins it",
		values: []string{NetworkTailscale, NetworkNone},
	},
	{
		access: str(func(c *Config) *string { return &c.Network.Public }, func(s *Settings) *string { return &s.Public }),
		flag:   "public", path: "network.public", scope: scopeOwner, section: SectionNetwork, parse: parseNetwork,
		usage:  "Public URL: tailscale (Funnel), none, or a network URL that gives the agent a public URL, such as an Agent Mesh relay",
		values: []string{NetworkTailscale, NetworkNone},
	},
	{
		access: str(func(c *Config) *string { return &c.Policy.PrivateAllowIncoming }, func(s *Settings) *string { return &s.PrivateAllowIncoming }),
		flag:   "private-allow-incoming", path: "policy.privateAllowIncoming", scope: scopeOwner, live: true, section: SectionAccess,
		usage:  "Who on the private network may call: everyone (or anyone) as members, or paired for only you and your pairings (default everyone)",
		values: []string{AccessEveryone, AccessPaired},
		def:    AccessEveryone,
	},
	{
		access: str(func(c *Config) *string { return &c.Policy.PublicAllowIncoming }, func(s *Settings) *string { return &s.PublicAllowIncoming }),
		flag:   "public-allow-incoming", path: "policy.publicAllowIncoming", scope: scopeOwner, live: true, section: SectionAccess,
		usage:  "Who on the public URL and in direct chats may call: paired for only you and your pairings, or anyone as guests (everyone works too) (default paired)",
		values: []string{AccessPaired, AccessAnyone},
		def:    AccessPaired,
	},
	{
		access: str(func(c *Config) *string { return &c.Policy.PrivateAllowOutgoing }, func(s *Settings) *string { return &s.PrivateAllowOutgoing }),
		flag:   "private-allow-outgoing", path: "policy.privateAllowOutgoing", scope: scopeOwner, live: true, section: SectionAccess,
		usage:  "Whom on the private network the agent may call: everyone, or contacts for only its contacts (default contacts)",
		values: []string{AccessEveryone, AccessContacts},
		def:    AccessContacts,
	},
	{
		access: strs(func(c *Config) *[]string { return &c.Policy.AllowEmails }, func(s *Settings) *[]string { return &s.AllowEmails }),
		flag:   "allow-email", path: "policy.allowEmails", scope: scopeOwner, live: true, section: SectionAccess, split: true,
		key: strings.ToLower, parse: trimSpace,
		usage: "People who may call the agent as members by a verified email, on any network: an `email`, or *@domain for Google Workspace sign-in or mail that passes DMARC; turns on Google sign-in at the public URL",
	},
	{
		access: access{
			get: func(c *Config) []string { return nonEmpty(guestRule(c).Storage) },
			put: func(c *Config, v []string) { setGuestRule(c, func(r *SandboxRule) { r.Storage = first(v) }) },
			arg: func(s *Settings) any { return &s.GuestStorage },
		},
		flag: "guest-storage", path: "policy.sandbox", scope: scopeOwner, live: true, section: SectionAccess,
		usage:  "What the agent container of guests, the callers nobody vouched for, gets of the workspace: shared, read-only, own (a private copy) or empty (default read-only)",
		values: StorageModes,
	},
	{
		access: access{
			list: true,
			get:  func(c *Config) []string { return guestRule(c).Secrets },
			put:  func(c *Config, v []string) { setGuestRule(c, func(r *SandboxRule) { r.Secrets = v }) },
			arg:  func(s *Settings) any { return &s.GuestSecrets },
		},
		flag: "guest-secrets", path: "policy.sandbox", scope: scopeOwner, live: true, section: SectionAccess, split: true,
		key: secretGrantKey, merge: mergeGuestSecrets,
		usage: "Secrets the agent container of guests gets: `names` from --secret, all, none, or NAME=secret:OTHER to pass the secret OTHER as NAME, such as a guest key of its own; replaces the list (default none)",
	},
	{
		access: sandboxRules(),
		flag:   SandboxSetting, path: "policy.sandbox", place: placeFile, scope: scopeOwner, live: true,
		key: sandboxRuleKey, show: showSandboxRule,
	},
	{
		access: str(func(c *Config) *string { return &c.Network.TailscaleControlURL }, func(s *Settings) *string { return &s.TailscaleControlURL }),
		flag:   "tailscale-control-url", path: "network.tailscaleControlURL", place: placeOperational, scope: scopeOwner, section: SectionNetwork,
		usage: "Headscale URL, such as https://headscale.example.com, instead of Tailscale's control server",
	},
	{
		access: storedSecret(func(s *Settings) *string { return &s.TailscaleAuthKey }),
		flag:   "tailscale-authkey", place: placeOperational, scope: scopeOwner, section: SectionNetwork,
		secret: SecretTailscaleKey, secretOnly: true,
		usage: "Tailscale auth key, to join without the login link",
	},
	{
		access: str(func(c *Config) *string { return &c.Network.Provider }, func(s *Settings) *string { return &s.NetworkProvider }),
		flag:   "network-provider", path: "network.provider", scope: scopeOwner, section: SectionNetwork,
		usage:  "Network provider that joins the network URL of --private and --public: " + strings.Join(netinstall.Names(), ", ") + ", a release URL or a path (default " + NetworkAgentMesh + ")",
		values: netinstall.Names(),
	},
	{
		access: storedSecret(func(s *Settings) *string { return &s.NetworkToken }),
		flag:   "network-token", place: placeOperational, scope: scopeOwner, section: SectionNetwork,
		secret: SecretNetworkToken, secretOnly: true, oldSecrets: []string{SecretRelayToken},
		usage: "Join token of the network, such as an Agent Mesh relay invite, to join without the sign-in link",
	},

	{
		access: token(MessengerTelegram, func(c *Config, v string) {
			c.Messengers.Telegram = nil
			if v != "" {
				c.Messengers.Telegram = &TelegramConfig{Token: v}
			}
		}, func(s *Settings) *string { return &s.Telegram }),
		flag: MessengerTelegram, path: "messengers.telegram.token", place: placeMessenger, scope: scopeOwner, live: true, secret: SecretTelegram,
	},
	{
		access: token(MessengerDiscord, func(c *Config, v string) {
			c.Messengers.Discord = nil
			if v != "" {
				c.Messengers.Discord = &DiscordConfig{Token: v}
			}
		}, func(s *Settings) *string { return &s.Discord }),
		flag: MessengerDiscord, path: "messengers.discord.token", place: placeMessenger, scope: scopeOwner, live: true, secret: SecretDiscord,
	},
	emailField("address", "address", "Email messenger: the agent's address",
		email(func(e *EmailConfig) *string { return &e.Address }, func(e *EmailSettings) *string { return &e.Address })),
	emailField("imap", "imap", "Email messenger: IMAP host:port, such as imap.example.com:993",
		email(func(e *EmailConfig) *string { return &e.IMAP }, func(e *EmailSettings) *string { return &e.IMAP })),
	emailField("smtp", "smtp", "Email messenger: SMTP host:port, such as smtp.example.com:465",
		email(func(e *EmailConfig) *string { return &e.SMTP }, func(e *EmailSettings) *string { return &e.SMTP })),
	emailField("username", "username", "Email messenger: login (default: the address)",
		email(func(e *EmailConfig) *string { return &e.Username }, func(e *EmailSettings) *string { return &e.Username })),
	emailSecret(emailField("password", "password", "Email messenger: password",
		email(func(e *EmailConfig) *string { return &e.Password }, func(e *EmailSettings) *string { return &e.Password })), SecretEmailPassword),
	emailField("mailbox", "mailbox", "Email messenger: mailbox to watch (default INBOX)",
		email(func(e *EmailConfig) *string { return &e.Mailbox }, func(e *EmailSettings) *string { return &e.Mailbox })),
	emailField("trusted-authserv", "trustedAuthServ", "Email messenger: authserv-id of your mail server's Authentication-Results",
		email(func(e *EmailConfig) *string { return &e.TrustedAuthServ }, func(e *EmailSettings) *string { return &e.TrustedAuthServ })),
	emailField("oauth-token-url", "oauthTokenURL", "Email messenger: OAuth token endpoint, such as https://login.microsoftonline.com/common/oauth2/v2.0/token",
		email(func(e *EmailConfig) *string { return &e.OAuthTokenURL }, func(e *EmailSettings) *string { return &e.OAuthTokenURL })),
	emailField("oauth-client-id", "oauthClientID", "Email messenger: OAuth client ID",
		email(func(e *EmailConfig) *string { return &e.OAuthClientID }, func(e *EmailSettings) *string { return &e.OAuthClientID })),
	emailSecret(emailField("oauth-client-secret", "oauthClientSecret", "Email messenger: OAuth client secret, if the client has one",
		email(func(e *EmailConfig) *string { return &e.OAuthClientSecret }, func(e *EmailSettings) *string { return &e.OAuthClientSecret })), SecretEmailClient),
	emailSecret(emailField("oauth-refresh-token", "oauthRefreshToken", "Email messenger: OAuth refresh token, which signs in with OAuth (XOAUTH2); the password is then unused",
		email(func(e *EmailConfig) *string { return &e.OAuthRefreshToken }, func(e *EmailSettings) *string { return &e.OAuthRefreshToken })), SecretEmailOAuth),
	{
		access: strs(func(c *Config) *[]string { return &c.Approvals.Allow }, func(s *Settings) *[]string { return &s.AllowTools }),
		flag:   "allow-tools", path: "approvals.allow", scope: scopeAgent, live: true, section: SectionApprovals, split: true, key: toolKey,
		splitEntry: splitToolEntries, merge: mergeToolEntries(false),
		usage:  "Tool `entries` approved without asking: ACP tool kinds (" + strings.Join(ToolKinds, ", ") + "), tool:<server>.<tool> for MCP tools, or command:<command> for shell commands; * matches any text, and the most specific entry of --allow-tools and --deny-tools decides",
		values: toolValues,
	},
	{
		access: strs(func(c *Config) *[]string { return &c.Approvals.Deny }, func(s *Settings) *[]string { return &s.DenyTools }),
		flag:   "deny-tools", path: "approvals.deny", scope: scopeAgent, live: true, section: SectionApprovals, split: true, key: toolKey,
		splitEntry: splitToolEntries, merge: mergeToolEntries(true),
		usage:  "Tool `entries` denied without asking, in the forms of --allow-tools",
		values: toolValues,
	},
	{
		access: strs(func(c *Config) *[]string { return &c.MCP.Disabled }, func(s *Settings) *[]string { return &s.DisableMCP }),
		flag:   "disable-mcp", path: "mcp.disabled", scope: scopeOwner, live: true, section: SectionWorkspace, split: true, key: identity, parse: trimSpace,
		usage: "MCP `servers` of the project's .mcp.json the agent doesn't get",
	},
	{
		access: str(func(c *Config) *string { return &c.Approvals.OwnerChat }, func(s *Settings) *string { return &s.OwnerChat }),
		flag:   "owner-chat", path: "approvals.ownerChat", scope: scopeOwner, live: true, section: SectionApprovals,
		usage:  "Where an owner answers the approvals of tasks nobody watches: `messenger[:who]`, with who an owner pairing, such as telegram or telegram:anna (default: the first of telegram, discord, email with a linked owner)",
		values: MessengerKinds,
	},
	{
		access: str(func(c *Config) *string { return &c.Limits.Memory }, func(s *Settings) *string { return &s.Memory }),
		flag:   "memory", path: "limits.memory", place: placeOperational, scope: scopeAgent, section: SectionSandbox,
		usage: "Container memory limit of at least 6m, such as 4g or 512m (default 4g)",
		def:   DefaultLimits.Memory,
	},
	{
		access: str(func(c *Config) *string { return &c.Limits.CPUs }, func(s *Settings) *string { return &s.CPUs }),
		flag:   "cpus", path: "limits.cpus", place: placeOperational, scope: scopeAgent, section: SectionSandbox,
		usage: "Container CPU limit, such as 2 or 1.5 (default 2)",
		def:   DefaultLimits.CPUs,
	},
	{
		access: num(func(c *Config) *int { return &c.Limits.PIDs }, func(s *Settings) *int { return &s.PIDs }),
		flag:   "pids", path: "limits.pids", place: placeOperational, scope: scopeAgent, section: SectionSandbox,
		unsetTo: fmt.Sprintf("the default of %d", DefaultLimits.PIDs),
		usage:   "Container process limit (default 512)",
		def:     strconv.Itoa(DefaultLimits.PIDs),
	},
	{
		access: str(func(c *Config) *string { return &c.Egress.Mode }, func(s *Settings) *string { return &s.Egress }),
		flag:   "egress", path: "egress.mode", scope: scopeOwner, section: SectionSandbox,
		usage:  "Where the sandbox may connect, a `mode`: internet (the public internet and the --egress-allow hosts), allowlist (only the --egress-allow hosts and the hosts of --inject-header and --inject-model-key, which must include the API of the model provider) or unrestricted (the network of Docker, or with --sandbox bwrap of this machine, the LAN and the tailnet included) (default internet)",
		values: egressrules.Modes,
		def:    egressrules.ModeInternet,
	},
	{
		access: strs(func(c *Config) *[]string { return &c.Egress.Allow }, func(s *Settings) *[]string { return &s.EgressAllow }),
		flag:   "egress-allow", path: "egress.allow", scope: scopeOwner, live: true, section: SectionSandbox, split: true,
		key: identity, parse: parseEgressRule,
		usage: "Host the sandbox may also reach, private ones included: a `rule` such as nas.lan, *.example.com, 192.168.1.20 or 192.168.1.0/24, with an optional :port",
	},
	{
		access: injectRules(false),
		flag:   InjectHeaderSetting, path: "inject", scope: scopeOwner, section: SectionSandbox,
		key: injectKey(false), merge: mergeInject(false),
		usage: "Header the server adds to the sandbox's HTTPS requests to a host, so that the agent doesn't see the secret in it: `host=Name: value`, with $NAME for a variable of your environment, stored in .a2a/state/secrets, such as 'api.github.com=Authorization: Bearer $GITHUB_TOKEN'; keyed by host",
	},
	{
		access: injectRules(true),
		flag:   InjectModelKeySetting, path: "inject", scope: scopeOwner, section: SectionSandbox,
		key: injectKey(true), merge: mergeInject(true),
		usage:  "API key the server adds to the sandbox's requests to a model provider; the agent gets a placeholder in the variable: `provider=NAME`, with provider one of " + strings.Join(egressrules.ProviderNames(), ", ") + " and NAME a variable of your environment, stored in .a2a/state/secrets, such as openrouter=OPENROUTER_API_KEY; keyed by provider",
		values: injectProviderValues(),
	},
	{
		access: str(func(c *Config) *string { return &c.Auth.GoogleClientID }, func(s *Settings) *string { return &s.GoogleClientID }),
		flag:   "google-client-id", path: "auth.googleClientID", place: placeOperational, scope: scopeOwner, section: SectionAccess, parse: parseEnvRef,
		usage: "Client ID of your own Google app for sign-in (optional)",
	},
	{
		access: str(func(c *Config) *string { return &c.Auth.GoogleClientSecret }, func(s *Settings) *string { return &s.GoogleClientSecret }),
		flag:   "google-client-secret", path: "auth.googleClientSecret", place: placeOperational, scope: scopeOwner, section: SectionAccess,
		secret: SecretGoogleClient,
		usage:  "Client secret of your own Google app",
	},
	{
		access: str(func(c *Config) *string { return &c.Backup.To }, func(s *Settings) *string { return &s.Backup }),
		flag:   "backup", path: "backup.to", place: placeOperational, scope: scopeOwner, section: SectionGeneral,
		usage: "Take backup snapshots to a directory, gs://bucket/prefix or s3://bucket/prefix",
	},
	{
		access: str(func(c *Config) *string { return &c.Backup.Key }, func(s *Settings) *string { return &s.BackupKey }),
		flag:   "backup-key", path: "backup.key", place: placeOperational, scope: scopeOwner, section: SectionGeneral,
		secret: SecretBackupKey,
		usage:  "Passphrase the snapshots are encrypted with; keep a copy away from the backups",
	},
	{
		access: str(func(c *Config) *string { return &c.Backup.Interval }, func(s *Settings) *string { return &s.BackupInterval }),
		flag:   "backup-interval", path: "backup.interval", place: placeOperational, scope: scopeOwner, section: SectionGeneral,
		usage: "Time between snapshots, a `duration` such as 30m or 1h (default 24h)",
	},
	{
		access: str(func(c *Config) *string { return &c.Backup.Retention }, func(s *Settings) *string { return &s.BackupRetention }),
		flag:   "backup-retention", path: "backup.retention", place: placeOperational, scope: scopeOwner, section: SectionGeneral,
		usage: "How long snapshots are kept, a `duration` in hours or days such as 48h or 7d; the latest is always kept (default 7d)",
	},
	{
		access: str(func(c *Config) *string { return &c.Voice.Service }, func(s *Settings) *string { return &s.Voice }),
		flag:   "voice", path: "voice.service", place: placeOperational, scope: scopeOwner, section: SectionGeneral, parse: parseVoice, merge: mergeVoice,
		usage:  "Speech `service` that transcribes voice notes and speaks replies: openai, gemini, or the URL of a server with the OpenAI audio API, such as http://localhost:8000/v1",
		values: speech.Services,
	},
	{
		access: str(func(c *Config) *string { return &c.Voice.Key }, func(s *Settings) *string { return &s.VoiceKey }),
		flag:   "voice-key", path: "voice.key", place: placeOperational, scope: scopeOwner, section: SectionGeneral,
		secret: SecretVoiceKey,
		usage:  "API key of the --voice service, which the agent doesn't get",
	},
	{
		access: str(func(c *Config) *string { return &c.Voice.Name }, func(s *Settings) *string { return &s.VoiceName }),
		flag:   "voice-name", path: "voice.name", place: placeOperational, scope: scopeOwner, section: SectionGeneral, parse: trimSpace,
		usage: "Voice of the spoken replies, a `name` the --voice service has, such as nova for openai, Puck for gemini or am_michael for speaches (default: the service's own)",
	},
	{
		access: str(func(c *Config) *string { return &c.TaskTTL }, func(s *Settings) *string { return &s.TaskTTL }),
		flag:   "task-ttl", path: "taskTTL", place: placeOperational, scope: scopeOwner, section: SectionGeneral,
		usage: "How long finished tasks are kept after their last update, a `duration` in hours or days such as 12h or 30d (default 30d); a chat conversation starts over when its last task is deleted",
	},
	{
		access: str(func(c *Config) *string { return &c.ContactRefresh }, func(s *Settings) *string { return &s.ContactRefresh }),
		flag:   "contact-refresh", path: "contactRefresh", place: placeOperational, scope: scopeOwner, live: true, section: SectionGeneral,
		usage: "How often the server fetches the agent cards of contacts and peers again, a `duration` such as 30m or 1h (default 1h)",
	},
}

// CardSkillsSetting names the skills of the agent card, which config.yaml
// sets.
const CardSkillsSetting = "card-skills"

// cardSkills reads and writes the card skills as one JSON entry each, so
// that the entries carry whole skills.
func cardSkills() access {
	return access{
		list: true,
		get: func(c *Config) []string {
			out := make([]string, 0, len(c.Card.Skills))
			for _, sk := range c.Card.Skills {
				data, err := json.Marshal(sk)
				if err != nil {
					continue
				}
				out = append(out, string(data))
			}
			return out
		},
		put: func(c *Config, v []string) {
			c.Card.Skills = nil
			for _, e := range v {
				var sk CardSkill
				if err := json.Unmarshal([]byte(e), &sk); err == nil {
					c.Card.Skills = append(c.Card.Skills, sk)
				}
			}
		},
		arg: func(*Settings) any { return nil },
	}
}

// cardSkillKey is the ID of a card skill entry, or the argument that names
// one.
func cardSkillKey(e string) string {
	var sk CardSkill
	if err := json.Unmarshal([]byte(e), &sk); err == nil {
		return sk.ID
	}
	return e
}

// emailField is the --email-<name> setting of the email messenger, with the
// key in messengers.email.
func emailField(name, key, usage string, a access) field {
	return field{
		access: a, flag: MessengerEmail + "-" + name, path: "messengers.email." + key,
		place: placeMessenger, scope: scopeOwner, live: true, usage: usage,
	}
}

func emailSecret(f field, name string) field {
	f.secret = name
	return f
}

// flagAliases are the old names of flags, which still work.
var flagAliases = map[string]string{"relay-token": "network-token"}

// CanonicalFlag returns the name of the flag that name stands for: name,
// or the flag it is an old name of.
func CanonicalFlag(name string) string {
	if to, ok := flagAliases[name]; ok {
		return to
	}
	return name
}

func lookupField(flag string) (field, bool) {
	flag = CanonicalFlag(flag)
	i := slices.IndexFunc(fields, func(f field) bool { return f.flag == flag })
	if i < 0 {
		return field{}, false
	}
	return fields[i], true
}

// SettingNames returns the names `config unset` accepts.
func SettingNames() []string {
	var out []string
	for _, f := range fields {
		if f.place != placeMessenger {
			out = append(out, f.flag)
		}
	}
	slices.Sort(out)
	return out
}

// CheckUnset reports why `config unset` refuses a setting by its name alone,
// before the agent's config is read.
func CheckUnset(setting string) error {
	f, ok := lookupField(setting)
	switch {
	case !ok:
		return &SettingsError{Err: fmt.Errorf("unknown setting %q: want one of %s", setting, strings.Join(SettingNames(), ", "))}
	case f.place == placeMessenger:
		kind, _, _ := strings.Cut(setting, "-")
		return &SettingsError{Err: fmt.Errorf("%s is a messenger setting: change it with `a2a-serve messenger add %s`, or remove the messenger with `a2a-serve messenger rm %s`", setting, kind, kind)}
	case f.place == placeAgent:
		return &SettingsError{Err: fmt.Errorf("the agent can't be unset; switch it with `a2a-serve config set --agent <name>`")}
	}
	return nil
}

// liveSetting reports whether f is a setting of `config set` that a running
// server applies without a restart.
func (f field) liveSetting() bool { return f.live && f.place != placeMessenger }

// LiveSettings returns the names of the settings of `config set` that a
// running server applies without a restart, in the order of the fields.
func LiveSettings() []string {
	var out []string
	for _, f := range fields {
		if f.liveSetting() {
			out = append(out, f.flag)
		}
	}
	return out
}

// IsLive reports whether a running server applies the setting without a
// restart.
func IsLive(setting string) bool {
	f, ok := lookupField(setting)
	return ok && f.live
}

// IsAgentSetting reports whether the setting defines what the agent is, as
// opposed to an owner setting, which decides where the agent is reachable,
// who may call it and how it is operated. A recipe sets only agent settings.
func IsAgentSetting(setting string) bool {
	f, ok := lookupField(setting)
	return ok && f.scope == scopeAgent
}

// AgentSettings returns a config with only the agent settings of c.
func (c *Config) AgentSettings() *Config {
	out := &Config{}
	for _, f := range fields {
		if f.scope == scopeAgent {
			f.put(out, slices.Clone(f.get(c)))
		}
	}
	return out
}

// OwnerSettings returns the owner settings c sets, which [Config.AgentSettings]
// leaves out.
func (c *Config) OwnerSettings() []string {
	var out []string
	for _, f := range fields {
		if f.scope == scopeOwner && len(f.get(c)) > 0 {
			out = append(out, f.flag)
		}
	}
	return out
}

// SettingValue is a setting of a config with the entries it holds.
type SettingValue struct {
	Setting string
	// Values are empty for a setting that is not set.
	Values []string
	// Secret says the values are references to stored secrets, or secrets
	// kept in config.yaml.
	Secret bool
	// Messenger says the setting belongs to a messenger.
	Messenger bool
}

// SettingValues returns every setting that config.yaml holds, in the order
// of the fields, set or not. Secrets kept in the secrets file alone are
// left out.
func (c *Config) SettingValues() []SettingValue {
	var out []SettingValue
	for _, f := range fields {
		if f.secretOnly {
			continue
		}
		out = append(out, SettingValue{
			Setting:   f.flag,
			Values:    slices.Clone(f.get(c)),
			Secret:    f.secret != "",
			Messenger: f.place == placeMessenger,
		})
	}
	return out
}

// Change is the difference of one setting between two configs.
type Change struct {
	Setting string `json:"setting"`
	// Old and New are set for scalars.
	Old string `json:"old,omitempty"`
	New string `json:"new,omitempty"`
	// Added and Removed are set for lists.
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	Live    bool     `json:"live"`
}

// Diff returns the settings which differ from old to next.
func Diff(old, next *Config) []Change {
	var out []Change
	for _, f := range fields {
		o, n := f.get(old), f.get(next)
		if slices.Equal(o, n) || f.def != "" && f.valueOr(o) == f.valueOr(n) {
			continue
		}
		c := Change{Setting: f.flag, Live: f.live}
		if f.list {
			for _, e := range n {
				if !slices.Contains(o, e) {
					c.Added = append(c.Added, f.shown(e))
				}
			}
			for _, e := range o {
				if !slices.Contains(n, e) {
					c.Removed = append(c.Removed, f.shown(e))
				}
			}
		} else {
			c.Old, c.New = first(o), first(n)
		}
		out = append(out, c)
	}
	return out
}

// shown returns how a change lists the entry e.
func (f field) shown(e string) string {
	if f.show == nil {
		return e
	}
	return f.show(e)
}

// valueOr returns the value of a scalar setting, which is def when empty.
func (f field) valueOr(v []string) string {
	if len(v) == 0 {
		return f.def
	}
	return v[0]
}

// Unset removes entries from a list setting, or the whole list without
// entries, or resets a scalar setting to its default. It returns the names
// of stored secrets which are no longer used, to delete.
func (d Dir) Unset(cfg *Config, setting string, entries []string) ([]string, error) {
	if err := CheckUnset(setting); err != nil {
		return nil, err
	}
	if setting == "secret" {
		names := entries
		if len(names) == 0 {
			names = cfg.Secrets
		}
		if err := cfg.Policy.checkSecretsUnused(names); err != nil {
			return nil, err
		}
		if err := cfg.checkInjectUnused(names); err != nil {
			return nil, err
		}
	}
	before := cfg.referencedSecrets()
	injected := cfg.InjectedSecrets()
	hadNetwork := cfg.Network.URL()
	var deleted []string
	f, _ := lookupField(setting)
	switch {
	case f.secretOnly && len(entries) > 0:
		return nil, unsetEntriesError(setting+" takes no entries", "", setting, entries)
	case f.secretOnly:
		deleted = append(deleted, f.secret)
		deleted = append(deleted, f.oldSecrets...)
	case !f.list && len(entries) > 0:
		return nil, unsetEntriesError(setting+" is not a list", " to reset it", setting, entries)
	case setting == "name":
		cfg.Name = d.DefaultName()
	case f.list && len(entries) > 0:
		cur := f.get(cfg)
		for _, arg := range entries {
			k := f.key(arg)
			i := slices.IndexFunc(cur, func(e string) bool { return f.key(e) == k })
			if i < 0 && allSettings(entries) {
				return nil, unsetEntriesError(setting+" has no entry "+arg, "", setting, entries)
			}
			if i < 0 {
				return nil, fmt.Errorf("%s %s is not set", setting, arg)
			}
			cur = slices.Delete(slices.Clone(cur), i, i+1)
		}
		f.put(cfg, cur)
	default:
		f.put(cfg, nil)
	}
	if f.path == "policy.allowEmails" && len(cfg.Policy.AllowEmails) == 0 && cfg.Auth.GoogleClientID != "" {
		return nil, agenterr.WithHint(errGoogleAppNeedsEmails, agenterr.HintConfigUnset, "google-client-id")
	}
	if e := cfg.Messengers.Email; e != nil && *e == (EmailConfig{}) {
		cfg.Messengers.Email = nil
	}
	cfg.Network.dropProviderWithoutURL(hadNetwork)
	// The key and the voice belong to the service, and are invalid without it.
	if f.path == "voice.service" {
		cfg.Voice = VoiceConfig{}
	}
	// The client ID and secret are one Google app, and invalid alone.
	if strings.HasPrefix(f.path, "auth.google") {
		cfg.Auth = AuthConfig{}
	}
	if f.path == "inject" {
		if err := cfg.dropInjectedSecrets(injected, nil); err != nil {
			return nil, err
		}
	}
	after := cfg.referencedSecrets()
	for name := range before {
		if !after[name] {
			deleted = append(deleted, name)
		}
	}
	slices.Sort(deleted)
	return deleted, nil
}

// Commands returns the commands which recreate the agent in an empty
// directory: `config set --agent` with the settings, then `messenger add`
// for each messenger, then `config set --owner-chat`, which needs its
// messenger, and `a2a-serve start` last. Secrets are passed as env:NAME;
// stored is used to tell which network secrets are set.
func (c *Config) Commands(stored Secrets) [][]string {
	h := c.Harness
	if !slices.Contains(Harnesses, h) {
		h = HarnessACP
	}
	set := []string{"a2a-serve", "config", "set", "--agent", h}
	ownerChat := []string{"a2a-serve", "config", "set"}
	messengers := map[string][]string{}
	for _, f := range fields {
		if f.flag == "name" && c.Name == "" {
			continue
		}
		switch {
		case f.flag == "owner-chat":
			ownerChat = appendFlag(ownerChat, f.flag, f.get(c)...)
		case f.secretOnly:
			if stored[f.secret] != "" {
				set = appendFlag(set, f.flag, SecretPrefix+f.secret)
			}
		case f.place == placeCore, f.place == placeOperational:
			set = appendFlag(set, f.flag, f.get(c)...)
		case f.place == placeMessenger:
			kind, _, _ := strings.Cut(f.flag, "-")
			flag := f.flag
			if kind != MessengerEmail {
				flag = "token"
			}
			messengers[kind] = appendFlag(messengers[kind], flag, f.get(c)...)
		}
	}
	out := [][]string{set}
	for _, kind := range MessengerKinds {
		if args := messengers[kind]; len(args) > 0 {
			out = append(out, append([]string{"a2a-serve", "messenger", "add", kind}, args...))
		}
	}
	if len(ownerChat) > 3 {
		out = append(out, ownerChat)
	}
	return append(out, []string{"a2a-serve", "start"})
}

// appendFlag appends --flag for each value, with stored secrets as env:NAME.
func appendFlag(args []string, flag string, values ...string) []string {
	for _, v := range values {
		if name, ok := strings.CutPrefix(v, SecretPrefix); ok {
			v = "env:" + name
		}
		args = append(args, "--"+flag, v)
	}
	return args
}

// ShellJoin quotes args for a POSIX shell.
func ShellJoin(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = shellquote.Quote(a)
	}
	return strings.Join(out, " ")
}

// shellSplit splits a command line ShellJoin made.
func shellSplit(s string) []string {
	if s == "" {
		return nil
	}
	argv, err := shlex.Split(s)
	if err != nil {
		// ShellJoin quotes every word, so this only happens for a line
		// written by hand; it runs as one word.
		return []string{s}
	}
	return argv
}

// MessengersDiffer reports whether a and b have different messengers.
func MessengersDiffer(a, b *Config) bool {
	return slices.ContainsFunc(fields, func(f field) bool {
		return f.place == placeMessenger && !slices.Equal(f.get(a), f.get(b))
	})
}

// CopyLive copies the settings a running server applies without a restart,
// other than messengers, from src to dst.
func CopyLive(dst, src *Config) {
	for _, f := range fields {
		if f.liveSetting() {
			f.put(dst, slices.Clone(f.get(src)))
		}
	}
	// The grant of a secret the running agent doesn't have yet, such as one
	// stored with the rule, waits for the restart that loads the secret.
	dst.Policy.Sandbox = loadedRules(dst.Policy.Sandbox, dst.Secrets)
}

// unsetEntriesError refuses the entries of setting for the reason why.
// When every entry is a setting too, it names the command that resets each.
func unsetEntriesError(why, purpose, setting string, entries []string) error {
	cmds := []string{"`a2a-serve config unset " + setting + "`"}
	if !allSettings(entries) {
		return fmt.Errorf("%s: run %s%s", why, cmds[0], purpose)
	}
	for _, e := range entries {
		cmds = append(cmds, "`a2a-serve config unset "+e+"`")
	}
	last := len(cmds) - 1
	return fmt.Errorf("%s, and unset takes one setting: run %s and %s", why, strings.Join(cmds[:last], ", "), cmds[last])
}

// allSettings reports whether every entry is a setting `config unset` resets.
func allSettings(entries []string) bool {
	return !slices.ContainsFunc(entries, func(e string) bool { return CheckUnset(e) != nil })
}

// label names the flag of f in errors.
func (f field) label() string {
	if f.flag == MessengerTelegram || f.flag == MessengerDiscord {
		return f.flag + " token"
	}
	return "--" + f.flag
}

// Flag is a settings flag of the CLI.
type Flag struct {
	Name    string
	Usage   string
	Section string
	// Value points to the value of the flag in [Settings]: a *string, *int
	// or *[]string.
	Value any
	// Split says commas also separate the values of a list.
	Split bool
	// KeepCommas says the settings split the values themselves, so the flag
	// keeps each value whole.
	KeepCommas bool
	// Secret says the flag takes secret values.
	Secret bool
	// Values are the completions of the flag.
	Values []string
	// UnsetTo describes the value of a number setting without an entry.
	// Its flag takes no 0, which stands for no entry.
	UnsetTo string
}

// FlagSet selects the settings flags of a command.
type FlagSet int

const (
	// AgentFlag is --agent, which `start` takes as its argument.
	AgentFlag FlagSet = 1 << iota
	// CoreFlags are the flags of `start <agent>` and `config set`.
	CoreFlags
	// OperationalFlags are the flags of `config set` only: limits,
	// network-provider options, backups and Google sign-in.
	OperationalFlags
	// EmailFlags are the --email-* flags of `messenger add email`.
	EmailFlags
)

func (p placement) flagSet() FlagSet {
	switch p {
	case placeAgent:
		return AgentFlag
	case placeOperational:
		return OperationalFlags
	case placeMessenger:
		return EmailFlags
	case placeFile:
		return 0
	}
	return CoreFlags
}

// Flags returns the flags of sets, bound to the fields of s.
func (s *Settings) Flags(sets FlagSet) []Flag {
	var out []Flag
	for _, f := range fields {
		// The bot tokens have no usage: they are the --token flag of
		// `messenger add`.
		if sets&f.place.flagSet() == 0 || f.usage == "" {
			continue
		}
		out = append(out, Flag{
			Name: f.flag, Usage: f.usage, Section: f.section, Value: f.arg(s), Split: f.split, KeepCommas: f.splitEntry != nil, Values: f.values, UnsetTo: f.unsetTo,
			// --secret takes NAME=value, stored under NAME.
			Secret: f.secret != "" || f.flag == "secret",
		})
	}
	return out
}

// SettingDoc describes a setting for the configuration reference.
type SettingDoc struct {
	// Flag is the flag which changes the setting, and Commands the commands
	// which take it. A FileOnly setting has no flag: Flag only names it.
	Flag     string
	Commands []string
	FileOnly bool
	// Key is the dotted key in config.yaml. A setting without one is kept
	// in the secrets file as Secret.
	Key    string
	Secret string
}

// SettingDocs describes the settings.
func SettingDocs() []SettingDoc {
	var out []SettingDoc
	for _, f := range fields {
		d := SettingDoc{Flag: f.flag, Key: f.path}
		if f.secretOnly {
			d.Secret = f.secret
		}
		switch f.place {
		case placeCore:
			d.Commands = []string{"start <agent>", "config set"}
		case placeAgent, placeOperational:
			d.Commands = []string{"config set"}
		case placeFile:
			d.FileOnly = true
			d.Commands = []string{"config edit"}
		case placeMessenger:
			kind, _, _ := strings.Cut(f.flag, "-")
			d.Commands = []string{"messenger add " + kind}
			if kind != MessengerEmail {
				d.Flag = "token"
			}
		}
		out = append(out, d)
	}
	return out
}
