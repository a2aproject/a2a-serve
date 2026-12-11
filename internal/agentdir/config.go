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
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/a2aproject/a2a-serve/internal/agentprofile"
	"github.com/a2aproject/a2a-serve/internal/fsutil"
	"github.com/a2aproject/a2a-serve/internal/sandboxrt"
)

// Config is the agent definition in .a2a/config.yaml. It holds no secrets:
// values like bot tokens are references of the form secret:<NAME>, resolved
// from the secrets file. Keys are camelCase; [ParseConfig] also reads the
// snake_case keys of older versions.
type Config struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Harness     string `yaml:"agent" json:"agent"`
	// LegacyHarness reads the agent from config files written before the
	// key was renamed; it is never written.
	LegacyHarness string `yaml:"harness,omitempty" json:"-"`
	// Command replaces the harness profile's command line, for any ACP agent.
	Command []string `yaml:"command,omitempty" json:"command,omitempty"`
	// Model is the model of the harness profile, in the agent's own format.
	Model string `yaml:"model,omitempty" json:"model,omitempty"`
	// Image overrides the container image of the harness profile.
	Image string `yaml:"image,omitempty" json:"image,omitempty"`
	// Sandbox is where the harness runs: docker (default) or local.
	Sandbox string `yaml:"sandbox,omitempty" json:"sandbox,omitempty"`
	// Workspace is a src[:ro] spec. Empty means the directory holding
	// .a2a; a relative source is relative to it.
	Workspace string `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	// Mounts are src[:dst][:ro] specs mounted besides the workspace.
	Mounts []string `yaml:"mounts,omitempty" json:"mounts,omitempty"`
	// AllowBroadMounts are the paths the Docker sandbox may mount although
	// they are the user's home directory, / or a directory that holds it.
	AllowBroadMounts []string `yaml:"allowBroadMounts,omitempty" json:"allowBroadMounts,omitempty"`
	// Secrets are the names of secrets passed to the harness as environment variables.
	Secrets []string `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	// Env are extra NAME=value pairs for the harness.
	Env []string `yaml:"env,omitempty" json:"env,omitempty"`
	// Port is the localhost port. Zero picks a free port on first run.
	Port int `yaml:"port,omitempty" json:"port,omitempty"`
	// TaskTTL is how long finished tasks are kept after their last update,
	// such as 30d. Default 30d.
	TaskTTL string `yaml:"taskTTL,omitempty" json:"taskTTL,omitempty"`
	// ContactRefresh is how often the server fetches the cards of contacts
	// and peers again, such as 1h. Default 1h.
	ContactRefresh string `yaml:"contactRefresh,omitempty" json:"contactRefresh,omitempty"`

	Card       CardConfig       `yaml:"card,omitempty" json:"card,omitzero"`
	Network    NetworkConfig    `yaml:"network,omitempty" json:"network,omitzero"`
	Messengers MessengersConfig `yaml:"messengers,omitempty" json:"messengers,omitzero"`
	Policy     PolicyConfig     `yaml:"policy,omitempty" json:"policy,omitzero"`
	Approvals  ApprovalsConfig  `yaml:"approvals,omitempty" json:"approvals,omitzero"`
	Limits     LimitsConfig     `yaml:"limits,omitempty" json:"limits,omitzero"`
	Egress     EgressConfig     `yaml:"egress,omitempty" json:"egress,omitzero"`
	// Inject are the headers the server adds to the Docker sandbox's
	// requests, so that the secrets they carry stay out of the sandbox.
	Inject []InjectRule `yaml:"inject,omitempty" json:"inject,omitempty"`
	Auth   AuthConfig   `yaml:"auth,omitempty" json:"auth,omitzero"`
	Backup BackupConfig `yaml:"backup,omitempty" json:"backup,omitzero"`
	MCP    MCPConfig    `yaml:"mcp,omitempty" json:"mcp,omitzero"`
	Voice  VoiceConfig  `yaml:"voice,omitempty" json:"voice,omitzero"`
}

// VoiceConfig is the speech service that transcribes voice notes and speaks
// replies.
type VoiceConfig struct {
	// Service is openai, or the URL of a server with the OpenAI audio API.
	// Empty turns voice off.
	Service string `yaml:"service,omitempty" json:"service,omitempty"`
	// Key references the API key of the service, which the agent doesn't
	// get.
	Key string `yaml:"key,omitempty" json:"key,omitempty"`
	// Name is the voice of the replies, a name of the service such as nova
	// or am_michael. Empty takes the service's default.
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
}

// On reports whether voice is set up, which adds the audio modes to the
// agent card and has the server transcribe and speak.
func (v VoiceConfig) On() bool { return v.Service != "" }

// EgressConfig decides where the Docker sandbox may connect.
type EgressConfig struct {
	// Mode is internet (default), allowlist or unrestricted.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Allow are the hosts, name suffixes, addresses and ranges the sandbox
	// may also reach, each with an optional port.
	Allow []string `yaml:"allow,omitempty" json:"allow,omitempty"`
}

// CardConfig is what the agent card tells callers about the agent besides
// its description.
type CardConfig struct {
	// Skills replace the card's default skill.
	Skills []CardSkill `yaml:"skills,omitempty" json:"skills,omitempty"`
}

// CardSkill is a skill of the agent card.
type CardSkill struct {
	ID string `yaml:"id" json:"id"`
	// Name defaults to the ID.
	Name        string   `yaml:"name,omitempty" json:"name,omitempty"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
	Tags        []string `yaml:"tags,omitempty" json:"tags,omitempty"`
}

// Bounds of the card skills.
const (
	MaxCardSkills           = 20
	MaxCardSkillDescription = 1000
)

func (c CardConfig) clone() CardConfig {
	c.Skills = slices.Clone(c.Skills)
	for i := range c.Skills {
		c.Skills[i].Tags = slices.Clone(c.Skills[i].Tags)
	}
	return c
}

// MCPConfig decides which MCP servers of the project's .mcp.json the agent
// gets.
type MCPConfig struct {
	// Disabled are the names of servers left out of the agent's sessions.
	Disabled []string `yaml:"disabled,omitempty" json:"disabled,omitempty"`
}

// MCPDisabled reports whether the MCP server name is turned off.
func (c *Config) MCPDisabled(name string) bool {
	return slices.Contains(c.MCP.Disabled, name)
}

// PolicyConfig decides who may call the agent besides the user running it,
// who is always an owner.
type PolicyConfig struct {
	// PrivateAllowIncoming is everyone or paired. Empty is everyone.
	PrivateAllowIncoming string `yaml:"privateAllowIncoming,omitempty" json:"privateAllowIncoming,omitempty"`
	// PublicAllowIncoming is paired or anyone. Empty is paired.
	PublicAllowIncoming string `yaml:"publicAllowIncoming,omitempty" json:"publicAllowIncoming,omitempty"`
	// AllowEmails are the emails, or *@domain, of people who may call.
	AllowEmails []string `yaml:"allowEmails,omitempty" json:"allowEmails,omitempty"`
	// PrivateAllowOutgoing is whom on the private network the agent may
	// call: everyone or contacts. Empty is contacts.
	PrivateAllowOutgoing string `yaml:"privateAllowOutgoing,omitempty" json:"privateAllowOutgoing,omitempty"`
	// Sandbox sets what the agent containers of callers get. The most
	// specific rule that matches a caller applies.
	Sandbox []SandboxRule `yaml:"sandbox,omitempty" json:"sandbox,omitempty"`
}

// Values of --private-allow-incoming, --public-allow-incoming and
// --private-allow-outgoing.
const (
	AccessEveryone = "everyone"
	AccessPaired   = "paired"
	AccessAnyone   = "anyone"
	AccessContacts = "contacts"
)

// normalize replaces the access word of the other network with the one the
// setting uses, so that --private-allow-incoming anyone and
// --public-allow-incoming everyone work. everyone and anyone mean the same.
func (p *PolicyConfig) normalize() {
	if p.PrivateAllowIncoming == AccessAnyone {
		p.PrivateAllowIncoming = AccessEveryone
	}
	if p.PrivateAllowOutgoing == AccessAnyone {
		p.PrivateAllowOutgoing = AccessEveryone
	}
	if p.PublicAllowIncoming == AccessEveryone {
		p.PublicAllowIncoming = AccessAnyone
	}
}

func (p PolicyConfig) clone() PolicyConfig {
	p.AllowEmails = slices.Clone(p.AllowEmails)
	p.Sandbox = cloneSandbox(p.Sandbox)
	return p
}

// AuthConfig is the owner's own Google app, which people sign in with.
type AuthConfig struct {
	// GoogleClientID and GoogleClientSecret are the owner's own Google app.
	// The secret is a secret reference.
	GoogleClientID     string `yaml:"googleClientID,omitempty" json:"googleClientID,omitempty"`
	GoogleClientSecret string `yaml:"googleClientSecret,omitempty" json:"googleClientSecret,omitempty"`
}

// BackupConfig configures the agent's backup snapshots.
type BackupConfig struct {
	// To is a directory, gs://bucket/prefix or s3://bucket/prefix.
	To string `yaml:"to,omitempty" json:"to,omitempty"`
	// Key references the secret snapshots are encrypted with.
	Key string `yaml:"key,omitempty" json:"key,omitempty"`
	// Interval is the time between snapshots, such as 1h. Default 24h.
	Interval string `yaml:"interval,omitempty" json:"interval,omitempty"`
	// Retention is how long snapshots are kept, such as 7d. Default 7d.
	Retention string `yaml:"retention,omitempty" json:"retention,omitempty"`
}

// Backup defaults.
const (
	DefaultBackupInterval  = 24 * time.Hour
	DefaultBackupRetention = 7 * 24 * time.Hour
)

// DefaultTaskTTL is how long finished tasks are kept after their last update.
const DefaultTaskTTL = 30 * 24 * time.Hour

// MinTaskTTL is the shortest task TTL, so that finished tasks stay long enough
// to read their results.
const MinTaskTTL = time.Hour

// TaskTTLDuration returns how long finished tasks are kept after their last update.
func (c *Config) TaskTTLDuration() time.Duration {
	if d, err := ParseDays(c.TaskTTL); err == nil {
		return d
	}
	return DefaultTaskTTL
}

// DefaultContactRefresh is how often the server fetches the cards of
// contacts and peers again.
const DefaultContactRefresh = time.Hour

// MinContactRefresh is the shortest period between refreshes of the cards.
const MinContactRefresh = time.Minute

// ContactRefreshDuration returns how often the server fetches the cards of
// contacts and peers again.
func (c *Config) ContactRefreshDuration() time.Duration {
	if d, err := ParseDays(c.ContactRefresh); err == nil {
		return d
	}
	return DefaultContactRefresh
}

// ParseDays parses a Go duration, or a number of days such as 7d.
func ParseDays(v string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(v, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 {
			return 0, &valueError{what: "duration", value: v, reason: "want a number of days such as 7d, or a duration such as 12h"}
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, &valueError{what: "duration", value: v, reason: "want a number of days such as 7d, or a duration such as 12h"}
	}
	return d, nil
}

// FormatDuration writes d the short way ParseDays reads: 7d for two days or
// more in whole days, then 36h, 30m, and a Go duration for the rest.
func FormatDuration(d time.Duration) string {
	switch {
	case d >= 48*time.Hour && d%(24*time.Hour) == 0:
		return strconv.Itoa(int(d/(24*time.Hour))) + "d"
	case d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	case d%time.Minute == 0:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	}
	return d.String()
}

// BackupInterval returns the time between snapshots.
func (b BackupConfig) BackupInterval() time.Duration {
	if d, err := ParseDays(b.Interval); err == nil {
		return d
	}
	return DefaultBackupInterval
}

// BackupRetention returns how long snapshots are kept.
func (b BackupConfig) BackupRetention() time.Duration {
	if d, err := ParseDays(b.Retention); err == nil {
		return d
	}
	return DefaultBackupRetention
}

// NetworkConfig selects the providers which make the agent reachable beyond
// localhost.
type NetworkConfig struct {
	// Private is tailscale, a network URL or empty.
	Private string `yaml:"private,omitempty" json:"private,omitempty"`
	// Public is tailscale, a network URL or empty.
	Public string `yaml:"public,omitempty" json:"public,omitempty"`
	// Provider is the network provider of the network URLs: a well-known
	// name, a release URL or a path. Empty is Agent Mesh.
	Provider string `yaml:"provider,omitempty" json:"provider,omitempty"`

	TailscaleControlURL string `yaml:"tailscaleControlURL,omitempty" json:"tailscaleControlURL,omitempty"`
}

// IsNetworkURL reports whether a --private or --public value names a
// network that a network provider joins, by its URL.
func IsNetworkURL(v string) bool { return strings.Contains(v, "://") }

// URL returns the network URL of --private or --public, or "".
func (n NetworkConfig) URL() string {
	if IsNetworkURL(n.Private) {
		return n.Private
	}
	if IsNetworkURL(n.Public) {
		return n.Public
	}
	return ""
}

// dropProviderWithoutURL clears the provider once the agent had a network
// URL and has none left, so leaving the network also drops its provider.
func (n *NetworkConfig) dropProviderWithoutURL(had string) {
	if had != "" && n.URL() == "" {
		n.Provider = ""
	}
}

// ProviderSpec returns the --network-provider of the network URLs: the
// setting, or Agent Mesh by default. It is empty without a network URL.
func (n NetworkConfig) ProviderSpec() string {
	if n.URL() == "" {
		return ""
	}
	if n.Provider == "" {
		return NetworkAgentMesh
	}
	return n.Provider
}

// MessengersConfig configures the messengers the agent is reachable from.
type MessengersConfig struct {
	Telegram *TelegramConfig `yaml:"telegram,omitempty" json:"telegram,omitempty"`
	Discord  *DiscordConfig  `yaml:"discord,omitempty" json:"discord,omitempty"`
	Email    *EmailConfig    `yaml:"email,omitempty" json:"email,omitempty"`
}

// TelegramConfig configures the Telegram bot of the agent.
type TelegramConfig struct {
	Token string `yaml:"token" json:"token"`
}

// DiscordConfig configures the Discord bot of the agent.
type DiscordConfig struct {
	Token string `yaml:"token" json:"token"`
}

// EmailConfig configures the mailbox of the agent.
type EmailConfig struct {
	// Address is the agent's own address.
	Address string `yaml:"address" json:"address"`
	// IMAP and SMTP are host:port. Port 993 and 465 use implicit TLS, others STARTTLS.
	IMAP     string `yaml:"imap" json:"imap"`
	SMTP     string `yaml:"smtp" json:"smtp"`
	Username string `yaml:"username,omitempty" json:"username,omitempty"`
	Password string `yaml:"password" json:"password"`
	Mailbox  string `yaml:"mailbox,omitempty" json:"mailbox,omitempty"`
	// TrustedAuthServ is the authserv-id of the Authentication-Results header
	// added by the receiving mail server. Only its verdicts are trusted.
	TrustedAuthServ string `yaml:"trustedAuthServ" json:"trustedAuthServ"`
	// OAuthRefreshToken, if set, signs in with OAuth (XOAUTH2), and Password
	// is unused. The access tokens come from OAuthTokenURL. The refresh token
	// and the client secret are secret references.
	OAuthTokenURL     string `yaml:"oauthTokenURL,omitempty" json:"oauthTokenURL,omitempty"`
	OAuthClientID     string `yaml:"oauthClientID,omitempty" json:"oauthClientID,omitempty"`
	OAuthClientSecret string `yaml:"oauthClientSecret,omitempty" json:"oauthClientSecret,omitempty"`
	OAuthRefreshToken string `yaml:"oauthRefreshToken,omitempty" json:"oauthRefreshToken,omitempty"`
}

// Messenger kinds.
const (
	MessengerTelegram = "telegram"
	MessengerDiscord  = "discord"
	MessengerEmail    = "email"
)

// MessengerKinds are the messengers an agent can be reached from.
var MessengerKinds = []string{MessengerTelegram, MessengerDiscord, MessengerEmail}

// SetMessenger configures the messenger of kind. A bot token is a secret
// reference; an empty token or nil email removes the messenger.
func (c *Config) SetMessenger(kind, token string, email *EmailConfig) error {
	switch kind {
	case MessengerTelegram:
		c.Messengers.Telegram = nil
		if token != "" {
			c.Messengers.Telegram = &TelegramConfig{Token: token}
		}
	case MessengerDiscord:
		c.Messengers.Discord = nil
		if token != "" {
			c.Messengers.Discord = &DiscordConfig{Token: token}
		}
	case MessengerEmail:
		c.Messengers.Email = email
	default:
		return fmt.Errorf("unknown messenger %q: want telegram, discord or email", kind)
	}
	return nil
}

// HasMessenger reports whether the messenger of kind is configured.
func (c *Config) HasMessenger(kind string) bool {
	switch kind {
	case MessengerTelegram:
		return c.Messengers.Telegram != nil
	case MessengerDiscord:
		return c.Messengers.Discord != nil
	case MessengerEmail:
		return c.Messengers.Email != nil
	}
	return false
}

// HasMessengers reports whether any messenger is configured.
func (c *Config) HasMessengers() bool {
	return slices.ContainsFunc(MessengerKinds, c.HasMessenger)
}

// MessengerToken returns the bot token reference of a telegram or discord
// messenger, or "" if it isn't configured.
func (c *Config) MessengerToken(kind string) string {
	switch {
	case kind == MessengerTelegram && c.Messengers.Telegram != nil:
		return c.Messengers.Telegram.Token
	case kind == MessengerDiscord && c.Messengers.Discord != nil:
		return c.Messengers.Discord.Token
	}
	return ""
}

// ApprovalsConfig decides who answers tool permission requests.
type ApprovalsConfig struct {
	// Allow and Deny are ACP tool kind globs answered without asking.
	Allow []string `yaml:"allow,omitempty" json:"allow,omitempty"`
	Deny  []string `yaml:"deny,omitempty" json:"deny,omitempty"`
	// OwnerChat is the chat, <messenger>[:<who>], where an owner answers the
	// questions of tasks nobody watches. Empty picks the first messenger
	// with a linked owner.
	OwnerChat string `yaml:"ownerChat,omitempty" json:"ownerChat,omitempty"`
	// RemovedApprovers holds an approvers key, which Validate rejects: who
	// started a task answers its questions now.
	RemovedApprovers []string `yaml:"approvers,omitempty" json:"-"`
}

// LimitsConfig are container resource limits.
type LimitsConfig struct {
	Memory string `yaml:"memory,omitempty" json:"memory,omitempty"`
	CPUs   string `yaml:"cpus,omitempty" json:"cpus,omitempty"`
	PIDs   int    `yaml:"pids,omitempty" json:"pids,omitempty"`
}

// DefaultLimits are the limits of a container when the config sets none.
var DefaultLimits = LimitsConfig(sandboxrt.DefaultLimits)

// defaultWorkspace is how config.yaml may spell the default workspace.
const defaultWorkspace = "."

// LocalURL is the agent's URL on this machine, empty before the first start
// picked its port.
func (c *Config) LocalURL() string {
	if c.Port == 0 {
		return ""
	}
	return "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(c.Port))
}

// LoadConfig reads and validates config.yaml.
func (d Dir) LoadConfig() (*Config, error) {
	cfg, err := d.ReadConfig()
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, &SettingsError{Err: FileProblems(err)}
	}
	return cfg, nil
}

// ReadConfig reads config.yaml without validating it, so that an invalid
// config can be fixed.
func (d Dir) ReadConfig() (*Config, error) {
	data, err := os.ReadFile(d.ConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s does not exist: %w", d.ConfigPath(), ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	cfg, err := ParseConfig(data)
	if err != nil {
		return nil, &SettingsError{Err: FileProblems(err)}
	}
	return cfg, nil
}

// ParseConfig parses the content of config.yaml.
func ParseConfig(data []byte) (*Config, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	var cfg Config
	if len(doc.Content) > 0 {
		renameLegacyKeys(doc.Content[0], reflect.TypeFor[Config](), "", nil)
		// Decoding first bounds aliases, which typeProblems follows, so it
		// rewords only the type errors of a document that decodes.
		if err := doc.Decode(&cfg); err != nil {
			var typeErr *yaml.TypeError
			if !errors.As(err, &typeErr) {
				return nil, err
			}
			var problems []error
			typeProblems(doc.Content[0], reflect.TypeFor[Config](), "", &problems)
			if len(problems) > 0 {
				return nil, errors.Join(problems...)
			}
			return nil, err
		}
	}
	cfg.normalize()
	return &cfg, nil
}

// PartialConfig decodes what it can of the config.yaml content data that
// [ParseConfig] rejects for values of the wrong type, leaving those values
// out. ok is false when data isn't YAML, and the config is empty then.
func PartialConfig(data []byte) (_ *Config, ok bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 {
		return &Config{}, false
	}
	renameLegacyKeys(doc.Content[0], reflect.TypeFor[Config](), "", nil)
	var cfg Config
	var typeErr *yaml.TypeError
	if err := doc.Decode(&cfg); err != nil && !errors.As(err, &typeErr) {
		return &Config{}, false
	}
	cfg.normalize()
	return &cfg, true
}

// normalize rewrites the values of a parsed config that have several
// spellings, such as legacy keys, to the one the server uses.
func (c *Config) normalize() {
	if c.Harness == "" {
		c.Harness = c.LegacyHarness
	}
	c.LegacyHarness = ""
	if c.Workspace == defaultWorkspace {
		c.Workspace = ""
	}
	if len(c.Mounts) == 0 {
		c.Mounts = nil
	}
	c.Policy.normalize()
}

// UnknownKey is a key of config.yaml that Config doesn't have.
type UnknownKey struct {
	// Path is the dotted path of the key, such as network.allowlist.
	Path string
	// Suggestion is the dotted path of the known key closest to it, or "".
	Suggestion string
}

func (k UnknownKey) String() string {
	if k.Suggestion == "" {
		return fmt.Sprintf("config.yaml has an unknown key %s, which the server ignores", k.Path)
	}
	return fmt.Sprintf("config.yaml has an unknown key %s: did you mean %s?", k.Path, k.Suggestion)
}

// UnknownKeys returns the keys of the config.yaml content data that Config
// doesn't have, sorted by path.
func UnknownKeys(data []byte) ([]UnknownKey, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	var out []UnknownKey
	renameLegacyKeys(doc.Content[0], reflect.TypeFor[Config](), "", nil)
	unknownKeys(doc.Content[0], reflect.TypeFor[Config](), "", &out)
	slices.SortFunc(out, func(a, b UnknownKey) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// UnknownConfigKeys returns the keys of config.yaml that Config doesn't
// have, sorted by path.
func (d Dir) UnknownConfigKeys() ([]UnknownKey, error) {
	data, err := os.ReadFile(d.ConfigPath())
	if err != nil {
		return nil, err
	}
	return UnknownKeys(data)
}

// LegacyKeys returns the keys of older versions, snake_case or renamed, in the
// config.yaml content data, as dotted paths, sorted. Saving the config
// renames them.
func LegacyKeys(data []byte) ([]string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	var out []string
	renameLegacyKeys(doc.Content[0], reflect.TypeFor[Config](), "", &out)
	slices.Sort(out)
	return out, nil
}

// yamlFields returns the types of the fields of a struct by their YAML keys.
func yamlFields(t reflect.Type) map[string]reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	out := map[string]reflect.Type{}
	for f := range t.Fields() {
		if name, _, _ := strings.Cut(f.Tag.Get("yaml"), ","); name != "" && name != "-" {
			out[name] = f.Type
		}
	}
	return out
}

// typeProblems appends a problem to out for each value of n, the node at
// the dotted path, whose kind t can't take, worded by its key rather than
// the Go type the YAML decoder would name.
func typeProblems(n *yaml.Node, t reflect.Type, path string, out *[]error) {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
		return
	}
	want, ok := kindOf(t)
	if !ok {
		return
	}
	if n.Kind != want {
		*out = append(*out, fmt.Errorf("line %d: %s wants %s, got %s", n.Line, path, describeType(t), describeNode(n)))
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		known := yamlFields(t)
		for i := 0; i+1 < len(n.Content); i += 2 {
			if ft, ok := known[n.Content[i].Value]; ok {
				typeProblems(n.Content[i+1], ft, joinPath(path, n.Content[i].Value), out)
			}
		}
	case reflect.Map:
		for i := 0; i+1 < len(n.Content); i += 2 {
			typeProblems(n.Content[i+1], t.Elem(), joinPath(path, n.Content[i].Value), out)
		}
	case reflect.Slice:
		for i, item := range n.Content {
			typeProblems(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i), out)
		}
	default:
		if err := n.Decode(reflect.New(t).Interface()); err != nil {
			*out = append(*out, fmt.Errorf("line %d: %s wants %s, got %s", n.Line, path, describeType(t), describeNode(n)))
		}
	}
}

// kindOf returns the kind of YAML node a value of t takes.
func kindOf(t reflect.Type) (yaml.Kind, bool) {
	switch t.Kind() {
	case reflect.Struct, reflect.Map:
		return yaml.MappingNode, true
	case reflect.Slice:
		return yaml.SequenceNode, true
	case reflect.String, reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return yaml.ScalarNode, true
	}
	return 0, false
}

func describeType(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Struct, reflect.Map:
		return "a mapping of keys"
	case reflect.Slice:
		return "a list"
	case reflect.Bool:
		return "true or false"
	case reflect.String:
		return "text"
	}
	return "a number"
}

func describeNode(n *yaml.Node) string {
	switch n.Kind {
	case yaml.MappingNode:
		return "a mapping"
	case yaml.SequenceNode:
		return "a list"
	}
	return fmt.Sprintf("%q", n.Value)
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func unknownKeys(n *yaml.Node, t reflect.Type, prefix string, out *[]UnknownKey) {
	if n.Kind == yaml.SequenceNode && t.Kind() == reflect.Slice {
		for i, item := range n.Content {
			unknownKeys(item, t.Elem(), fmt.Sprintf("%s[%d].", strings.TrimSuffix(prefix, "."), i), out)
		}
		return
	}
	known := yamlFields(t)
	if known == nil || n.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		key := n.Content[i].Value
		ft, ok := known[key]
		if !ok {
			k := UnknownKey{Path: prefix + key}
			if s := closestKey(key, t); s != "" {
				k.Suggestion = prefix + s
			}
			*out = append(*out, k)
			continue
		}
		unknownKeys(n.Content[i+1], ft, prefix+key+".", out)
	}
}

// closestKey returns the key of the struct t which key most likely
// misspells, or "". Removed keys, hidden from JSON, aren't suggested.
func closestKey(key string, t reflect.Type) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	var names []string
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "" || name == "-" || f.Tag.Get("json") == "-" {
			continue
		}
		names = append(names, name)
	}
	return Closest(key, names)
}

// Closest returns the one of names which name most likely misspells, or "".
func Closest(name string, names []string) string {
	best, bestDist := "", max(1, len(name)/3)+1
	for _, n := range names {
		if d := editDistance(foldKey(name), foldKey(n)); d < bestDist {
			best, bestDist = n, d
		}
	}
	return best
}

// editDistance returns the Levenshtein distance between a and b.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// renameLegacyKeys renames the keys of older versions in n, a node of type
// t: snake_case keys to the camelCase keys they match, such as task_ttl to
// taskTTL, and the [renamedKeys] to their new names. It appends
// their dotted paths to renamed if it is set. A key whose new key is also
// set is left alone.
func renameLegacyKeys(n *yaml.Node, t reflect.Type, prefix string, renamed *[]string) {
	known := yamlFields(t)
	if known == nil || n.Kind != yaml.MappingNode {
		return
	}
	set := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		set[n.Content[i].Value] = true
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		key := n.Content[i]
		if _, ok := known[key.Value]; !ok {
			if name := legacyKeyName(known, prefix, key.Value); name != "" && !set[name] {
				if renamed != nil {
					*renamed = append(*renamed, prefix+key.Value)
				}
				key.Value, set[name] = name, true
			}
		}
		if ft, ok := known[key.Value]; ok {
			renameLegacyKeys(n.Content[i+1], ft, prefix+key.Value+".", renamed)
		}
	}
}

// renamedKeys are the keys of older versions that have another name now, by
// their dotted path with the key folded.
var renamedKeys = map[string]string{
	"policy.privateaccess": "privateAllowIncoming",
	"policy.publicaccess":  "publicAllowIncoming",
}

// legacyKeyName returns the key of known, the keys at prefix, that the
// legacy key stands for, or "".
func legacyKeyName(known map[string]reflect.Type, prefix, key string) string {
	if name, ok := renamedKeys[prefix+foldKey(key)]; ok {
		return name
	}
	if !strings.Contains(key, "_") {
		return ""
	}
	for name := range known {
		if foldKey(name) == foldKey(key) {
			return name
		}
	}
	return ""
}

func foldKey(k string) string { return strings.ToLower(strings.ReplaceAll(k, "_", "")) }

// MarshalConfig returns the content of config.yaml for cfg.
func MarshalConfig(cfg *Config) ([]byte, error) {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return append([]byte(configHeader), data...), nil
}

const configHeader = "# Agent definition for `a2a-serve`. Secrets are kept in state/secrets, never here.\n"

// SaveConfig writes config.yaml. The comments of the saved file and the keys
// Config doesn't have are kept.
func (d Dir) SaveConfig(cfg *Config) error {
	if err := d.Init(); err != nil {
		return err
	}
	old, err := os.ReadFile(d.ConfigPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := MergeConfig(old, cfg)
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(d.ConfigPath(), data, 0o644)
}

// MergeConfig returns the content of config.yaml for cfg, editing the node
// tree of old, the saved content, so that its comments and unknown keys
// stay. Without a saved mapping, it returns [MarshalConfig].
func MergeConfig(old []byte, cfg *Config) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(old, &doc); err != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return MarshalConfig(cfg)
	}
	var next yaml.Node
	if err := next.Encode(cfg); err != nil {
		return nil, err
	}
	t := reflect.TypeFor[Config]()
	renameLegacyKeys(doc.Content[0], t, "", nil)
	mergeMapping(doc.Content[0], &next, t)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// mergeMapping sets the keys of the mapping dst, a node of the struct t, to
// the values in src. Keys t doesn't have stay, and known keys missing from
// src are removed, unless they hold unknown keys.
func mergeMapping(dst, src *yaml.Node, t reflect.Type) {
	known := yamlFields(t)
	values := map[string]*yaml.Node{}
	for i := 0; i+1 < len(src.Content); i += 2 {
		values[src.Content[i].Value] = src.Content[i+1]
	}
	var content []*yaml.Node
	kept := map[string]bool{}
	for i := 0; i+1 < len(dst.Content); i += 2 {
		k, v := dst.Content[i], dst.Content[i+1]
		ft, ok := known[k.Value]
		if !ok {
			content = append(content, k, v)
			continue
		}
		if kept[k.Value] {
			continue
		}
		next, set := values[k.Value]
		if !set && ft.Kind() == reflect.Pointer {
			// A nil pointer is removed with its unknown keys, which would
			// otherwise decode as a new empty struct.
			continue
		}
		if !set {
			// An empty struct is omitted, but its unknown keys stay.
			next = &yaml.Node{Kind: yaml.MappingNode}
		}
		v = mergeValue(v, next, ft)
		if !set && (v.Kind != yaml.MappingNode || len(v.Content) == 0) {
			continue
		}
		kept[k.Value] = true
		content = append(content, k, v)
	}
	for i := 0; i+1 < len(src.Content); i += 2 {
		if !kept[src.Content[i].Value] {
			content = append(content, src.Content[i], src.Content[i+1])
		}
	}
	dst.Content = content
}

// mergeValue returns the node for next, a value of type t, in place of
// old. An unchanged value keeps old, with its style and comments.
func mergeValue(old, next *yaml.Node, t reflect.Type) *yaml.Node {
	if old.Kind == yaml.MappingNode && next.Kind == yaml.MappingNode && yamlFields(t) != nil {
		mergeMapping(old, next, t)
		return old
	}
	a, b := reflect.New(t), reflect.New(t)
	if old.Decode(a.Interface()) == nil && next.Decode(b.Interface()) == nil && reflect.DeepEqual(a.Interface(), b.Interface()) {
		return old
	}
	next.HeadComment, next.LineComment, next.FootComment = old.HeadComment, old.LineComment, old.FootComment
	return next
}

// LockConfig runs fn holding the advisory lock of config.yaml, so that
// read-modify-write cycles of several processes don't lose changes. The
// lock file lives in the state directory, which is never committed.
func (d Dir) LockConfig(fn func() error) error {
	if err := d.mkdirState(); err != nil {
		return err
	}
	return fsutil.WithLock(filepath.Join(d.StateDir(), configFile), fn)
}

// UpdateConfig applies fn to the saved config and saves the result, holding
// the lock of config.yaml so that updates from several processes don't lose
// changes. A config.yaml that fails to parse is left alone and returned as
// the error.
func (d Dir) UpdateConfig(fn func(*Config) error) error {
	return d.LockConfig(func() error {
		cfg, err := d.LoadOrNewConfig()
		if err != nil {
			return err
		}
		if err := fn(cfg); err != nil {
			return err
		}
		return d.SaveConfig(cfg)
	})
}

// Clone returns a deep copy of c.
func (c *Config) Clone() *Config {
	out := *c
	out.Command = slices.Clone(c.Command)
	out.Mounts = slices.Clone(c.Mounts)
	out.AllowBroadMounts = slices.Clone(c.AllowBroadMounts)
	out.Secrets = slices.Clone(c.Secrets)
	out.Env = slices.Clone(c.Env)
	out.Approvals.Allow = slices.Clone(c.Approvals.Allow)
	out.Approvals.Deny = slices.Clone(c.Approvals.Deny)
	out.Approvals.RemovedApprovers = slices.Clone(c.Approvals.RemovedApprovers)
	out.Policy = c.Policy.clone()
	out.MCP.Disabled = slices.Clone(c.MCP.Disabled)
	out.Card = c.Card.clone()
	out.Egress.Allow = slices.Clone(c.Egress.Allow)
	out.Inject = slices.Clone(c.Inject)
	if t := c.Messengers.Telegram; t != nil {
		out.Messengers.Telegram = &TelegramConfig{Token: t.Token}
	}
	if dc := c.Messengers.Discord; dc != nil {
		out.Messengers.Discord = &DiscordConfig{Token: dc.Token}
	}
	if e := c.Messengers.Email; e != nil {
		email := *e
		out.Messengers.Email = &email
	}
	return &out
}

// Mount is a parsed src[:dst][:ro] spec.
type Mount = agentprofile.Mount

// ParseMount parses a src[:dst][:ro] spec. A missing dst mirrors src; a
// relative src is relative to the current directory.
func ParseMount(spec string) (Mount, error) {
	return parseMount(spec, "")
}

// ParseMount parses a src[:dst][:ro] spec of the agent's config. A relative
// src is relative to the agent directory.
func (d Dir) ParseMount(spec string) (Mount, error) {
	return parseMount(spec, d.Root)
}

// parseMount parses spec, resolving a relative src against base, or the
// current directory if base is empty.
func parseMount(spec, base string) (Mount, error) {
	parts := strings.Split(spec, ":")
	m := Mount{}
	if n := len(parts); n > 1 && parts[n-1] == "ro" {
		m.ReadOnly = true
		parts = parts[:n-1]
	}
	switch len(parts) {
	case 1:
		m.Src = parts[0]
	case 2:
		m.Src, m.Dst = parts[0], parts[1]
	default:
		return Mount{}, &valueError{what: "mount", value: spec, reason: "want src[:dst][:ro]"}
	}
	if m.Src == "" {
		return Mount{}, &valueError{what: "mount", value: spec, reason: "empty source"}
	}
	src, err := expandHome(m.Src)
	if err != nil {
		return Mount{}, err
	}
	if base != "" && !filepath.IsAbs(src) {
		src = filepath.Join(base, src)
	}
	if m.Src, err = filepath.Abs(src); err != nil {
		return Mount{}, err
	}
	if m.Dst == "" {
		m.Dst = m.Src
	}
	if !filepath.IsAbs(m.Dst) {
		return Mount{}, &valueError{what: "mount", value: spec, reason: "destination must be absolute"}
	}
	m.Dst = filepath.Clean(m.Dst)
	return m, nil
}

// parseWorkspaceMount parses a src[:ro] workspace spec like [parseMount].
// The workspace has no destination of its own: ACP sessions get it as
// their cwd, so the agent sees it at its path on this machine.
func parseWorkspaceMount(spec, base string) (Mount, error) {
	m, err := parseMount(spec, base)
	if ve, ok := errors.AsType[*valueError](err); ok {
		ve.what = "workspace"
		if strings.HasPrefix(ve.reason, "want ") {
			ve.reason = "want src[:ro]"
		}
	}
	if err != nil {
		return Mount{}, err
	}
	if m.Dst != m.Src {
		return Mount{}, &valueError{what: "workspace", value: spec, reason: "want src[:ro]; the agent sees the workspace at its own path, and --mount takes a destination"}
	}
	return m, nil
}

// WorkspaceMount returns the parsed workspace of the agent, by default the
// directory holding .a2a.
func (d Dir) WorkspaceMount(cfg *Config) (Mount, error) {
	if cfg.Workspace == "" {
		return Mount{Src: d.Root, Dst: d.Root}, nil
	}
	m, err := parseWorkspaceMount(cfg.Workspace, d.Root)
	if err != nil {
		return Mount{}, fmt.Errorf("workspace: %w", err)
	}
	return m, nil
}

// Mounts returns the parsed mounts of the agent, the workspace first.
func (d Dir) Mounts(cfg *Config) ([]Mount, error) {
	ws, err := d.WorkspaceMount(cfg)
	if err != nil {
		return nil, err
	}
	out := []Mount{ws}
	for _, spec := range cfg.Mounts {
		m, err := d.ParseMount(spec)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func expandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
}
