// Package config holds archied's configuration types. Loading lives in
// internal/infrastructure/configuration.
package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/archie-platform/archie-core/internal/domain/identity"
	orgdomain "github.com/archie-platform/archie-core/internal/domain/org"
)

// Duration is a time.Duration that unmarshals from TOML strings ("60s").
type Duration time.Duration

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON encodes a Duration using the same string representation as TOML.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Std().String())
}

// UnmarshalJSON decodes a duration string such as "60s".
func (d *Duration) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("duration must be a string: %w", err)
	}
	return d.UnmarshalText([]byte(value))
}

func (d Duration) Std() time.Duration { return time.Duration(d) }

// The operations an execution identity may be permitted through a forge
// connection. Read-only is the clone; a task that writes asks for push, and
// one that opens or updates a pull request asks for pr.
const (
	OperationClone = "clone"
	OperationPush  = "push"
	OperationPR    = "pr"
)

// Operations is every operation, in vocabulary order.
func Operations() []string { return []string{OperationClone, OperationPush, OperationPR} }

// ValidOperation reports whether op is one of the shipped operations.
func ValidOperation(op string) bool { return slices.Contains(Operations(), op) }

// ForgeConnection is one organisation-owned connection to a forge: where it
// is, how to authenticate and which external account that authentication
// belongs to. It is the organisation's own resource, not a copy of the
// instance's root configuration.
type ForgeConnection struct {
	// ID is the stable reference a repository binding and a permission name.
	ID string `json:"id"`
	// Name is the operator-facing label.
	Name string `json:"name"`
	// Type selects the forge implementation: the name of an enabled forge
	// extension, or the compiled-in forge of that name.
	Type string `json:"type"`
	// Host is the forge's host, e.g. "github.com".
	Host string `json:"host"`
	// Account is the external account the credential authenticates as. It is
	// recorded, and checked against the account a verification actually
	// reached; it is never used to infer authority.
	Account string `json:"account"`
	// Token references the credential. The connection records the reference,
	// never a token value.
	Token SecretRef `json:"token"`
	// CommitName and CommitEmail author commits made through the connection.
	// Empty falls back to the account and the forge's default email.
	CommitName  string `json:"commit_name,omitempty"`
	CommitEmail string `json:"commit_email,omitempty"`
	// SigningKey references an OpenSSH private key that signs those commits.
	// Unset leaves them unsigned.
	SigningKey SecretRef `json:"signing_key,omitzero"`
	// Permits names, per execution identity ID, the operations that identity
	// may perform through this connection. An identity with no entry may
	// perform none: the connection itself is not a grant.
	Permits map[string][]string `json:"permits,omitempty"`
}

// Permitted reports whether the identity may perform op through this
// connection.
func (c ForgeConnection) Permitted(identityID, op string) bool {
	return slices.Contains(c.Permits[identityID], op)
}

// Repo is one managed repository.
type Repo struct {
	Owner string `toml:"owner" json:"owner" yaml:"owner"`
	Name  string `toml:"name" json:"name" yaml:"name"`
	// Connection names the ForgeConnection this repository is reached
	// through. Empty is a repository the instance's root forge owns.
	Connection string `toml:"connection" json:"connection" yaml:"connection"`
	// Instructions are the repository's layer of the instructions every agent
	// run on it follows.
	Instructions string `toml:"instructions" json:"instructions,omitempty" yaml:"instructions"`
	// Base is the branch PRs target. Defaults to "main".
	Base string `toml:"base" json:"base" yaml:"base"`
	// Gate is the repo's gate command list, e.g. [["go","vet","./..."],
	// ["task","check"]]. The last command is the test runner, which TDD's repro
	// stage expects to fail.
	Gate [][]string `toml:"gate" json:"gate" yaml:"gate"`
	// Tooling is the commands that install what this repository's gate needs
	// (protoc plugins, linters, code generators) in the order they run. They
	// run in the task worktree before any gate step; an empty list installs
	// nothing, which is the default for a repository that needs nothing.
	Tooling [][]string `toml:"tooling" json:"tooling" yaml:"tooling"`
	// Protect lists path suffixes agents must never write directly  --
	// generated files (e.g. "_templ.go") whose sources they should edit
	// instead. Enforced environmentally via agentloop.ProtectPaths.
	Protect []string `toml:"protect" json:"protect" yaml:"protect"`

	// Ecosystem selects a default preflight check and test-file glob
	// ("go", "python", "node", "rust", or "custom"). Empty defaults
	// to "go" for backward compatibility.
	Ecosystem string `toml:"ecosystem" json:"ecosystem" yaml:"ecosystem"`
	// Preflight is an explicit override for the ecosystem's default
	// preflight commands. Empty inherits the ecosystem default.
	Preflight [][]string `toml:"preflight" json:"preflight" yaml:"preflight"`
	// TestGlob is an explicit override for the ecosystem's default
	// test-file pattern (e.g. "*_test.go"). Empty inherits the
	// ecosystem default.
	TestGlob string `toml:"test_glob" json:"test_glob" yaml:"test_glob"`
	// PersistentStorage creates a named Docker volume for this repo
	// (<instance>-repo-<owner>-<repo>) mounted at /data/repo. The volume
	// survives task completion and retains data across tasks. Use for
	// repos with expensive build artifacts or large dependency trees.
	PersistentStorage bool `toml:"persistent_storage" json:"persistent_storage" yaml:"persistent_storage"`
	// MaxRetries caps how many times a parked task is retried before
	// being permanently parked (status "dead"). 0 means use the
	// global Config.MaxRetries.
	MaxRetries int `toml:"max_retries" json:"max_retries" yaml:"max_retries"`
	// AllowConcurrent lets several tasks run for this repo at once instead of
	// one at a time.
	AllowConcurrent bool `toml:"allow_concurrent" json:"allow_concurrent" yaml:"allow_concurrent"`
}

// Protected reports whether path matches a protected suffix.
func (r Repo) Protected(path string) bool {
	for _, suf := range r.Protect {
		if strings.HasSuffix(path, suf) {
			return true
		}
	}
	return false
}

// effectiveEcosystem returns the ecosystem to use, defaulting to "go"
// when unset (backward compatibility: pre-ecosystem configs are Go).
func (r Repo) effectiveEcosystem() string {
	if r.Ecosystem != "" {
		return r.Ecosystem
	}
	return "go"
}

// ResolvedPreflight returns the preflight commands for this repo.
// Explicit Preflight wins; otherwise the ecosystem default; empty
// for unknown ecosystems and "custom".
func (r Repo) ResolvedPreflight() [][]string {
	if len(r.Preflight) > 0 {
		return r.Preflight
	}
	if eco, ok := ecosystems[r.effectiveEcosystem()]; ok {
		return eco.Preflight
	}
	return nil
}

// ResolvedTestGlob returns the test-file glob pattern for this repo.
func (r Repo) ResolvedTestGlob() string {
	if r.TestGlob != "" {
		return r.TestGlob
	}
	if eco, ok := ecosystems[r.effectiveEcosystem()]; ok {
		return eco.TestGlob
	}
	return ""
}

func (r Repo) FullName() string { return r.Owner + "/" + r.Name }

func (r Repo) BaseBranch() string {
	if r.Base == "" {
		return "main"
	}
	return r.Base
}

// EffectiveMaxRetries returns the per-repo override when set (>0),
// otherwise the global default.
func (r Repo) EffectiveMaxRetries(global int) int {
	if r.MaxRetries > 0 {
		return r.MaxRetries
	}
	return global
}

// Budgets bound every agent stage, and TaskWallClock the whole task run. Zero
// disables a limit.
type Budgets struct {
	MaxSteps        int      `toml:"max_steps" json:"max_steps" yaml:"max_steps"`
	WallClock       Duration `toml:"wall_clock" json:"wall_clock" yaml:"wall_clock"`
	GateMaxFailures int      `toml:"gate_max_failures" json:"gate_max_failures" yaml:"gate_max_failures"`
	TaskWallClock   Duration `toml:"task_wall_clock" json:"task_wall_clock" yaml:"task_wall_clock"`
}

// Provider configures one LLM provider for the runtime catalogue.
type Provider struct {
	Class     string    `toml:"class" yaml:"class" json:"class"`
	APIKeyEnv string    `toml:"api_key_env" yaml:"api_key_env" json:"api_key_env"`
	APIKey    SecretRef `toml:"api_key" yaml:"api_key" json:"-"`
	BaseURL   string    `toml:"base_url" yaml:"base_url" json:"base_url"`
	// Disabled marks a configured provider whose api_key could not be
	// resolved at boot. It is runtime state, not a setting: without it a
	// disabled provider is indistinguishable from one the operator never
	// configured, and the model catalogue would serve it from an ambient
	// environment variable.
	Disabled bool `toml:"-" yaml:"-" json:"-"`
}

// Forge configures the code forge integration.
type Forge struct {
	Type  string    `toml:"type" yaml:"type"`
	Host  string    `toml:"host" yaml:"host"`
	Token SecretRef `toml:"token" yaml:"token"`
}

// Dispatch configures how archied discovers work and reacts on pickup.
type Dispatch struct {
	// Trigger is how tasks are discovered: "assignee" (poll assigned
	// issues), "label" (poll labelled issues), or "either" (both).
	Trigger string `toml:"trigger" json:"trigger" yaml:"trigger"`
	// AckReaction is the emoji reaction posted on issue pickup. Set
	// ack_reaction = "off" in TOML to disable it; Load normalises that
	// sentinel to an empty string for callers.
	AckReaction string `toml:"ack_reaction" json:"ack_reaction" yaml:"ack_reaction"`
}

// MemoryConfig holds memory engine configuration.
type MemoryConfig struct {
	// Engine selects among the domain/memory engine family
	// (internal/domain/memory). Empty resolves to "builtin", the
	// file-writing store under work_dir -- the same behaviour as an
	// absent [memory] section entirely.
	Engine string `toml:"engine" yaml:"engine" json:"engine"`
}

// MCPServer describes one MCP server connection.
type MCPServer struct {
	Name      string   `toml:"name" yaml:"name" json:"name"`
	Transport string   `toml:"transport" yaml:"transport" json:"transport"`
	Command   string   `toml:"command" yaml:"command" json:"command,omitempty"`
	Args      []string `toml:"args" yaml:"args" json:"args,omitempty"`
	WorkDir   string   `toml:"work_dir" yaml:"work_dir" json:"work_dir,omitempty"`
	URL       string   `toml:"url" yaml:"url" json:"url,omitempty"`
	// Headers are additional HTTP headers sent with every request (auth, etc.).
	Headers map[string]string `toml:"headers" yaml:"headers" json:"headers,omitempty"`
	// SSEEndpoint is the GET URL for the server→client event stream.
	SSEEndpoint string `toml:"sse_endpoint" yaml:"sse_endpoint" json:"sse_endpoint,omitempty"`

	// ParallelToolCalls allows concurrent tool calls to this server. Default
	// false: one call at a time.
	ParallelToolCalls bool `toml:"parallel_tool_calls" yaml:"parallel_tool_calls" json:"parallel_tool_calls"`
}

// ToolPolicy holds tool execution limits. A negative size limit means no
// limit; zero means the default.
type ToolPolicy struct {
	// MaxResultChars caps a single tool result before it reaches the model.
	// Tools that set ToolEntry.MaxResultSizeChars override it.
	MaxResultChars int `toml:"max_result_chars" yaml:"max_result_chars" json:"max_result_chars"`

	// SpillDir is where results too large to inline are written so the model
	// can be handed a path instead of losing the content. Empty disables
	// spilling, leaving inline truncation as the only option.
	SpillDir string `toml:"spill_dir" yaml:"spill_dir" json:"spill_dir"`
}

// WebFetchConfig controls the web_fetch tool.
type WebFetchConfig struct {
	// Enabled advertises the tool to the model; nil means true. Read it with
	// IsEnabled.
	Enabled *bool `toml:"enabled" yaml:"enabled" json:"enabled"`

	// Timeout bounds one fetch including redirects.
	Timeout Duration `toml:"timeout" yaml:"timeout" json:"timeout"`

	// MaxBytes bounds how much of a response body is read.
	MaxBytes int64 `toml:"max_bytes" yaml:"max_bytes" json:"max_bytes"`

	// AllowPrivateNetworks permits fetching loopback, private and
	// link-local addresses. Off by default: this daemon's own dashboard,
	// NATS and the Docker API answer on those, and the URL to fetch
	// arrives through chat, which is an untrusted path.
	AllowPrivateNetworks bool `toml:"allow_private_networks" yaml:"allow_private_networks" json:"allow_private_networks"`
}

// IsEnabled reports whether the fetch tool should be registered, treating an
// absent setting as enabled.
func (c WebFetchConfig) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

// MinimaxConfig controls the generate_video tool. Disabled unless configured.
type MinimaxConfig struct {
	// Enabled advertises the tool. Defaults to false (see the type doc).
	Enabled bool `toml:"enabled" yaml:"enabled" json:"enabled"`

	// APIKey authenticates against the MiniMax API.
	APIKey SecretRef `toml:"api_key" yaml:"api_key" json:"-"`

	// BaseURL overrides the API host. Empty uses the client's built-in
	// default. Exists for a proxy or a self-hosted-compatible endpoint,
	// not expected to be set in normal operation.
	BaseURL string `toml:"base_url" yaml:"base_url" json:"base_url,omitempty"`
}

// IsEnabled reports whether the video-generation tool should be
// registered.
func (c MinimaxConfig) IsEnabled() bool { return c.Enabled }

// ToolsConfig holds MCP server and tool policy configuration.
type ToolsConfig struct {
	MCPServers []MCPServer    `toml:"mcp_servers" yaml:"mcp_servers" json:"mcp_servers"`
	Policy     ToolPolicy     `toml:"tool_policy" yaml:"tool_policy" json:"tool_policy"`
	WebFetch   WebFetchConfig `toml:"web_fetch" yaml:"web_fetch" json:"web_fetch"`
	Minimax    MinimaxConfig  `toml:"minimax" yaml:"minimax" json:"minimax"`
}

// Config is the daemon configuration.
type Config struct {
	// Instance names this deployment among others on the same host. It comes
	// from ARCHIE_INSTANCE, never the file, because it selects the file.
	Instance string   `toml:"-" yaml:"-"`
	Services Services `toml:"services" yaml:"services"`
	// TLS is the certificate every gRPC hop uses. Restart-required.
	TLS     TLS    `toml:"tls" yaml:"tls"`
	WorkDir string `toml:"work_dir" yaml:"work_dir"`
	// SkillsDir is an optional directory of */SKILL.md skills. Its workflows
	// override built-ins.
	SkillsDir string `toml:"skills_dir" yaml:"skills_dir"`
	// MaxRetries caps how many times a parked task is retried before
	// being permanently parked (status "dead"). Defaults to 3.
	MaxRetries int `toml:"max_retries" yaml:"max_retries"`
	// IntakePerPass caps how many tasks one issue poll creates, so a backlog
	// found at once (the first poll after an outage) drains over several
	// passes. Defaults to 20.
	IntakePerPass int `toml:"intake_per_pass" yaml:"intake_per_pass"`
	// StateDir is the host directory archie keeps non-database state in: the
	// embedded NATS store and its endpoint file, the task-log registry, and
	// the readiness disk probe's data target. Bootstrap-only.
	StateDir string `toml:"state_dir" yaml:"state_dir"`
	// DatabaseURL is the PostgreSQL URL the services open at boot. Required;
	// bootstrap-only.
	DatabaseURL string `toml:"database_url" yaml:"database_url"`
	// MigrationDatabaseURL is the PostgreSQL URL migrations and schema-changing
	// recovery run under: a role that owns the schema, not the one serving
	// requests. Empty falls back to DatabaseURL, which is how a single-role
	// install keeps working. Bootstrap-only.
	MigrationDatabaseURL string   `toml:"migration_database_url" yaml:"migration_database_url"`
	PollInterval         Duration `toml:"poll_interval" yaml:"poll_interval"`
	// Label marks issues archie should pick up.
	Label   string `toml:"label" yaml:"label"`
	BotUser string `toml:"bot_user" yaml:"bot_user"`
	// Org is this identity's org. Empty means
	// "default": the org a single-operator install's one identity belongs to.
	// A credential binding whose Org does not match a run's identity never
	// resolves for it, regardless of what the identity is granted.
	Org string `toml:"org" yaml:"org"`
	// GrantedCredentials names the credential services this identity may use.
	// Empty grants none.
	GrantedCredentials []string `toml:"granted_credentials" yaml:"granted_credentials"`
	// IdentityGrants replaces GrantedCredentials for the identity whose ID
	// keys it. Set only from the dashboard's identity grants.
	IdentityGrants map[string][]string `toml:"-" yaml:"-" json:"-"`
	// BotEmail is the git author email; defaults to the GitHub noreply
	// address for BotUser.
	BotEmail string   `toml:"bot_email" yaml:"bot_email"`
	Forge    Forge    `toml:"forge" yaml:"forge"`
	Dispatch Dispatch `toml:"dispatch" yaml:"dispatch"`

	// Models maps a model alias ("default", "fast", "embedding") to a
	// runtime model ref ("provider/model"). Resolve it with ResolveModel.
	Models map[string]string `toml:"models" yaml:"models"`

	Providers map[string]Provider `toml:"providers" yaml:"providers"`

	Budgets    Budgets         `toml:"budgets" yaml:"budgets"`
	Web        Web             `toml:"web" yaml:"web"`
	Health     Health          `toml:"health" yaml:"health"`
	Log        Log             `toml:"log" yaml:"log"`
	Telemetry  Telemetry       `toml:"telemetry" yaml:"telemetry"`
	Notify     Notify          `toml:"notify" yaml:"notify"`
	NATS       NATSConfig      `toml:"nats" yaml:"nats"`
	Containers ContainerConfig `toml:"containers" yaml:"containers"`
	Chat       ChatConfig      `toml:"chat" yaml:"chat"`
	Capture    CaptureConfig   `toml:"capture" yaml:"capture"`
	// Distribution seeds where releases and the extension catalogue come
	// from; once stored, the dashboard's settings own them.
	Distribution Distribution   `toml:"distribution" yaml:"distribution"`
	Access       AccessConfig   `toml:"access" yaml:"access"`
	Bindings     BindingsConfig `toml:"bindings" yaml:"bindings"`

	// Memory holds memory provider configuration (from config.memory.yaml).
	Memory MemoryConfig `toml:"memory" yaml:"memory"`

	// Tools holds MCP server and tool policy configuration (from config.tools.yaml).
	Tools ToolsConfig `toml:"tools" yaml:"tools"`

	// Identities declares multiple identities, each with its own repos.
	// Empty uses the single-identity fields.
	Identities  []IdentityConfig       `toml:"identities" yaml:"identities"`
	Repos       []Repo                 `toml:"repos" yaml:"repos"`
	ModelLimits map[string]ModelLimits `toml:"-" yaml:"-" json:"-"`

	// Curators are curator definitions seeded from [[curators]].
	Curators []CuratorDefinition `toml:"curators" yaml:"curators" json:"curators,omitempty"`
}

// MigrationURL is the URL migrations and schema-changing recovery run under.
// It falls back to DatabaseURL so an install that has not split the runtime
// and migration roles behaves as it always has.
func (c Config) MigrationURL() string {
	if c.MigrationDatabaseURL != "" {
		return c.MigrationDatabaseURL
	}
	return c.DatabaseURL
}

// IdentityConfig is a per-identity configuration subset. Forge access comes
// from the identity's organisation connections; runtime settings come from
// the shared control plane.
type IdentityConfig struct {
	// Name identifies this identity in logs, events, and NATS subject
	// namespaces (archie.<name>.task.<type>). Required when Identities
	// is non-empty.
	Name string `toml:"name" yaml:"name"`
	// BotUser is the forge username for this identity's git commits and
	// API calls. Required.
	BotUser string `toml:"bot_user" yaml:"bot_user"`
	// BotEmail is the git author email. Falls back to a forge-appropriate
	// default from BotUser when empty.
	BotEmail string `toml:"bot_email" yaml:"bot_email"`
	// Org overrides the shared Org for this identity. Empty inherits it.
	Org string `toml:"org" yaml:"org"`
	// GrantedCredentials overrides the shared GrantedCredentials for this
	// identity. Nil (absent) inherits it; a present, empty list grants none
	// -- an explicit empty list turns grants off, needed
	// because a plain nil already means "not set" here.
	GrantedCredentials *[]string `toml:"granted_credentials" yaml:"granted_credentials"`
	Repos              []Repo    `toml:"repos" yaml:"repos"`
}

type ModelLimits struct {
	ContextWindow   int `json:"context_window"`
	MaxOutputTokens int `json:"max_output_tokens"`
	// Reasoning marks a reasoning-class model. It is derived from the model
	// catalogue (never operator-authored) and carried to the agent worker so a
	// task-scoped MCP sampling request omits the max-token bound those models
	// reject, exactly as the daemon's chat path does.
	Reasoning bool `json:"reasoning,omitempty"`
}

// TaskConfig is the non-secret subset of Config needed to run workflow
// stages. It is safe to send to an archie-agent container.
type TaskConfig struct {
	// BotUser and BotEmail are non-secret commit attribution carried to the
	// sandbox because the worker owns local deterministic commits.
	BotUser     string                 `json:"bot_user"`
	BotEmail    string                 `json:"bot_email"`
	Models      map[string]string      `json:"models"`
	ModelLimits map[string]ModelLimits `json:"model_limits,omitempty"`
	Budgets     Budgets                `json:"budgets"`
	// MaxRetries is the global retry/remediation cap workflow stages read
	// (remediate's round cap via Repo.EffectiveMaxRetries). It is carried to the
	// worker for the same reason as Budgets: the stage that enforces it runs
	// inside archie-agent, not the daemon.
	MaxRetries int        `json:"max_retries"`
	Dispatch   Dispatch   `json:"dispatch"`
	Forge      TaskForge  `json:"forge"`
	ToolPolicy ToolPolicy `json:"tool_policy"`
}

// TaskForge is the non-secret forge configuration needed by workflow stages.
type TaskForge struct {
	Host string `json:"host"`
}

// ForTask returns a detached, non-secret snapshot of the configuration fields
// needed to run a workflow.
func (c Config) ForTask() TaskConfig {
	return TaskConfig{
		BotUser:     c.BotUser,
		BotEmail:    c.BotEmail,
		Models:      cloneStringMap(c.Models),
		ModelLimits: c.aliasedModelLimits(),
		Budgets:     c.Budgets,
		MaxRetries:  c.MaxRetries,
		Dispatch:    Dispatch{Trigger: c.Dispatch.Trigger, AckReaction: c.Dispatch.AckReaction},
		Forge:       TaskForge{Host: c.Forge.Host},
		ToolPolicy:  c.Tools.Policy,
	}
}

// aliasedModelLimits keeps the limits of the models an alias can resolve to.
// Workflows reach a model only through Models, so the rest of the provider
// catalogue would only bloat every attempt's captured configuration.
func (c Config) aliasedModelLimits() map[string]ModelLimits {
	var out map[string]ModelLimits
	for _, ref := range c.Models {
		if l, ok := c.ModelLimits[ref]; ok {
			if out == nil {
				out = make(map[string]ModelLimits)
			}
			out[ref] = l
		}
	}
	return out
}

// ToConfig expands a TaskConfig back into a Config with only the carried
// fields populated  --  everything else (Repos, NATS, Containers, Providers,
// secrets) is zero. Used by archie-agent to reconstruct the Config value
// workflow stages read via TaskContext.Cfg.
func (tc TaskConfig) ToConfig() Config {
	return Config{
		BotUser:     tc.BotUser,
		BotEmail:    tc.BotEmail,
		Models:      cloneStringMap(tc.Models),
		ModelLimits: maps.Clone(tc.ModelLimits),
		Budgets:     tc.Budgets,
		MaxRetries:  tc.MaxRetries,
		Dispatch:    Dispatch{Trigger: tc.Dispatch.Trigger, AckReaction: tc.Dispatch.AckReaction},
		Forge:       Forge{Host: tc.Forge.Host},
		Tools:       ToolsConfig{Policy: tc.ToolPolicy},
	}
}

func cloneStringMap(src map[string]string) map[string]string {
	if src == nil {
		return nil
	}
	dst := make(map[string]string, len(src))
	maps.Copy(dst, src)
	return dst
}

// Clone returns a deep copy of c.
func (c Config) Clone() Config {
	c.Models = cloneStringMap(c.Models)
	c.ModelLimits = maps.Clone(c.ModelLimits)
	c.Providers = maps.Clone(c.Providers)
	c.Repos = cloneRepos(c.Repos)
	c.Identities = cloneIdentities(c.Identities)
	c.Chat.Telegram.AllowedUserIDs = append([]int64(nil), c.Chat.Telegram.AllowedUserIDs...)
	c.Bindings.PreviousEncryptionKeys = append([]SecretRef(nil), c.Bindings.PreviousEncryptionKeys...)
	c.Tools.MCPServers = cloneMCPServers(c.Tools.MCPServers)
	// Services is a map of structs, so the header is shared by the value copy
	// above and yaml.Unmarshal writes keys into whatever map it is handed. Without
	// this line an overlay -- or a dashboard PATCH -- rewrites the PUBLISHED
	// snapshot in place, which is the mutation Clone exists to prevent.
	c.Services = maps.Clone(c.Services)
	if c.Tools.WebFetch.Enabled != nil {
		v := *c.Tools.WebFetch.Enabled
		c.Tools.WebFetch.Enabled = &v
	}
	return c
}

func cloneRepos(repos []Repo) []Repo {
	if repos == nil {
		return nil
	}
	out := make([]Repo, len(repos))
	for i, r := range repos {
		r.Gate = cloneStringSlices(r.Gate)
		r.Tooling = cloneStringSlices(r.Tooling)
		r.Protect = append([]string(nil), r.Protect...)
		r.Preflight = cloneStringSlices(r.Preflight)
		out[i] = r
	}
	return out
}

func cloneIdentities(ids []IdentityConfig) []IdentityConfig {
	if ids == nil {
		return nil
	}
	out := make([]IdentityConfig, len(ids))
	for i, id := range ids {
		id.Repos = cloneRepos(id.Repos)
		out[i] = id
	}
	return out
}

func cloneMCPServers(servers []MCPServer) []MCPServer {
	if servers == nil {
		return nil
	}
	out := make([]MCPServer, len(servers))
	for i, s := range servers {
		s.Args = append([]string(nil), s.Args...)
		s.Headers = maps.Clone(s.Headers)
		out[i] = s
	}
	return out
}

func cloneStringSlices(ss [][]string) [][]string {
	if ss == nil {
		return nil
	}
	out := make([][]string, len(ss))
	for i, s := range ss {
		out[i] = append([]string(nil), s...)
	}
	return out
}

// NATS mode values for NATSConfig.Mode. The zero value (empty) resolves from
// URL; these are the explicit spellings, shared with configuration validation
// so the two cannot drift.
const (
	NATSModeEmbedded = "embedded"
	NATSModeExternal = "external"
)

// NATSConfig configures NATS JetStream. Mode is "embedded" (default) or
// "external", which requires URL; empty Mode is external when URL is set.
type NATSConfig struct {
	// Mode selects embedded or external. Empty resolves from URL.
	Mode string `toml:"mode" yaml:"mode"`
	// URL is the NATS server address, e.g. "nats://localhost:4222".
	// Required when Mode is "external"; must be empty otherwise.
	URL string `toml:"url" yaml:"url"`
	// TokenEnv names an env var holding the external broker's instance token:
	// the password of the "archie-callout" auth user, and the token archie's own
	// services log in with. Required when Mode is "external". Embedded mode
	// generates a per-start token.
	TokenEnv string `toml:"token_env" yaml:"token_env"`
	// CalloutIssuerSeedEnv names an env var holding the account nkey seed whose
	// public key the broker lists as its auth_callout issuer. Required when
	// Mode is "external": the broker defers every login to archied, so a task
	// container holds only its run credential.
	CalloutIssuerSeedEnv string `toml:"callout_issuer_seed_env" yaml:"callout_issuer_seed_env"`
}

// CaptureConfig configures the unbound webhook capture endpoint.
// All fields have defaults; an empty
// [capture] section is valid and produces them -- capture is on by default.
type CaptureConfig struct {
	// Retention is how long a captured event is kept. Zero means 7 days.
	Retention Duration `toml:"retention" yaml:"retention"`
	// MaxEvents caps the table at this many newest rows; older rows are
	// pruned on every insert regardless of age. Zero means the 5000 default.
	MaxEvents int `toml:"max_events" yaml:"max_events"`
	// MaxBodyBytes rejects (413) any single POST body larger than this
	// before it is read into memory. Zero means the 256 KiB default.
	MaxBodyBytes int `toml:"max_body_bytes" yaml:"max_body_bytes"`
	// RatePerSecond and RateBurst configure the per-remote-address rate limit on
	// capture requests. Zero means 1 req/s, burst 5.
	RatePerSecond float64 `toml:"rate_per_second" yaml:"rate_per_second"`
	RateBurst     int     `toml:"rate_burst" yaml:"rate_burst"`
}

// AccessConfig configures the access surfaces: the stored policy chain and
// the denial records the State Store keeps.
type AccessConfig struct {
	// DenialRetention is how long a recorded access denial is kept before
	// the State Store's sweep deletes it. Zero means the 90-day default.
	DenialRetention Duration `toml:"denial_retention" yaml:"denial_retention"`
}

// BindingsConfig configures the playbook-binding store (t2db). When
// EncryptionKey is unset, binding secrets are persisted as plaintext
// (legacy behaviour); when set, they are AES-256-GCM encrypted at rest
type BindingsConfig struct {
	// EncryptionKey is the active key that seals new binding secrets. It must
	// name the env engine: the State Store resolves it before extension engines
	// exist.
	// Resolved through the secret registry (engine + key) at startup; the
	// resolved material must be 32 bytes of high-entropy randomness.
	// A nil/empty ref disables encryption and keeps current behaviour.
	EncryptionKey SecretRef `toml:"encryption_key" yaml:"encryption_key"`
	// PreviousEncryptionKeys retains older key material so rows sealed
	// under a previous rotation still decrypt. Each is resolved the same
	// way as EncryptionKey; entries are decrypt-only.
	PreviousEncryptionKeys []SecretRef `toml:"previous_encryption_keys" yaml:"previous_encryption_keys"`
}

// Task runtimes, the values of ContainerConfig.Runtime.
const (
	RuntimeDocker    = "docker"
	RuntimeOpenShell = "openshell"
)

// OpenShellConfig locates the OpenShell gateway task sandboxes run on.
type OpenShellConfig struct {
	// Address is the gateway, "http://host:port" for plaintext or
	// "host:port" for TLS.
	Address string `toml:"address" yaml:"address" json:"address"`
	// Workspace is the gateway workspace sandboxes are created in. Empty
	// means "default".
	Workspace string `toml:"workspace" yaml:"workspace" json:"workspace"`
	// Token resolves to the gateway's bearer token. Zero sends none, which
	// only a gateway allowing unauthenticated users accepts.
	Token SecretRef `toml:"token" yaml:"token" json:"token"`
	// CAFile, CertFile and KeyFile are PEM files for a gateway that requires
	// mutual TLS: the CA its server certificate is checked against, and the
	// client certificate and key archie presents. Empty uses no client
	// certificate.
	CAFile   string `toml:"ca_file" yaml:"ca_file" json:"ca_file"`
	CertFile string `toml:"cert_file" yaml:"cert_file" json:"cert_file"`
	KeyFile  string `toml:"key_file" yaml:"key_file" json:"key_file"`
	// ServicesHost is the DNS name sandboxes reach this host's NATS and State
	// Store by when those are addressed by IP or loopback: sandbox policy
	// admits TCP only to DNS names, and never to loopback.
	ServicesHost string `toml:"services_host" yaml:"services_host" json:"services_host"`
}

// ContainerConfig configures Docker sandbox execution of archie-agent.
type ContainerConfig struct {
	// Image is the Docker image task workers run (e.g. "registry.example.com/archie/archie-agent:v1").
	// There is no default: validation requires it so a fresh instance is told
	// at startup rather than at the first failed pull.
	Image string `toml:"image" yaml:"image"`
	// MaxConcurrency limits simultaneous daemon tasks and containers.
	// Tasks from the same repository remain serialised. 0 = no limit.
	MaxConcurrency int `toml:"max_concurrency" yaml:"max_concurrency"`
	// MaxUptime caps a container's lifetime before recycling.
	MaxUptime Duration `toml:"max_uptime" yaml:"max_uptime"`
	// VolumeTTL is the maximum age of persistent per-repo storage before
	// automatic cleanup. It also bounds the host-side Git object cache used
	// to seed isolated task worktrees.
	VolumeTTL Duration `toml:"volume_ttl" yaml:"volume_ttl"`
	// PullPolicy controls image pulling: "missing" (default) or "always".
	PullPolicy string `toml:"pull_policy" yaml:"pull_policy"`
	// Network is the Docker network the egress relay joins. Empty uses the
	// daemon's own network, then the default bridge.
	Network string `toml:"network" yaml:"network"`
	// Runtime is what task agents run in: RuntimeDocker (the default when
	// empty) or RuntimeOpenShell. Applies on restart.
	Runtime string `toml:"runtime" yaml:"runtime"`
	// OpenShell is the gateway task sandboxes run on when Runtime is
	// RuntimeOpenShell. Applies on restart.
	OpenShell OpenShellConfig `toml:"openshell" yaml:"openshell"`
	// EgressHosts are the hosts, "host" or "host:port" (443 by default), any
	// tool in a task's sandbox may reach on either runtime, such as package
	// registries. A one-label wildcard ("*.example.com") matches subdomains.
	EgressHosts []string `toml:"egress_hosts" yaml:"egress_hosts" json:"egress_hosts"`
	// Profiles are named agent profiles a workflow selects with `profile:`.
	// Stored as their own control-plane resource.
	Profiles map[string]AgentProfile `toml:"profiles" yaml:"profiles" json:"-"`
	// Credentials binds credential service names to org secrets. Stored as
	// their own control-plane resource.
	Credentials []CredentialBinding `toml:"credentials" yaml:"credentials" json:"-"`
	// RegistryAuth resolves to a Docker registry.AuthConfig JSON document for
	// pulling from a private registry. Zero means anonymous pulls. File-only;
	// needs a restart.
	RegistryAuth SecretRef `toml:"registry_auth" yaml:"registry_auth" json:"-"`
}

// CredentialBinding maps one credential service name, such as a model
// provider's, to an org secret.
type CredentialBinding struct {
	Service string `toml:"service" yaml:"service"`
	// Org is the org this binding belongs to. Empty means the default org. A
	// run whose identity's Org does not match never resolves this binding,
	// however it is granted.
	Org string `toml:"org" yaml:"org"`
	// Secret is where the key's real value is resolved from.
	Secret SecretRef `toml:"secret" yaml:"secret"`
}

// BoundCredentials returns the bindings a run may use: services that are
// declared, granted, and belong to org.
func (c ContainerConfig) BoundCredentials(org string, granted, declared []string) map[string]CredentialBinding {
	org = credentialOrg(org)
	grantedSet := make(map[string]bool, len(granted))
	for _, g := range granted {
		grantedSet[g] = true
	}
	declaredSet := make(map[string]bool, len(declared))
	for _, d := range declared {
		declaredSet[d] = true
	}
	out := make(map[string]CredentialBinding)
	for _, b := range c.Credentials {
		b.Org = credentialOrg(b.Org)
		if b.Org != org || !grantedSet[b.Service] || !declaredSet[b.Service] {
			continue
		}
		out[b.Service] = b
	}
	return out
}

// CredentialAccess returns the org and granted credential services of the
// identity named name: System's, each overridden by the identity's own when
// it sets one. Unknown identities receive no grants.
func (c Config) CredentialAccess(name string) (org string, granted []string) {
	org, granted = c.Org, c.GrantedCredentials
	if name == string(identity.SystemID) {
		return credentialOrg(org), granted
	}
	for _, id := range c.Identities {
		if id.Name != name && string(identity.StableID(id.Name)) != name {
			continue
		}
		if id.Org != "" {
			org = id.Org
		}
		if id.GrantedCredentials != nil {
			granted = *id.GrantedCredentials
		}
		return credentialOrg(org), granted
	}
	if services, ok := c.IdentityGrants[name]; ok {
		return credentialOrg(org), services
	}
	return credentialOrg(org), nil
}

func credentialOrg(value string) string {
	if value == "" {
		return string(orgdomain.DefaultOrgID)
	}
	return value
}

// ValidateCredentialBindings rejects a binding with an empty service name, no
// secret, or a duplicated (service, org) pair: two bindings resolving the same
// credential in the same org is ambiguous, not a fallback chain.
func (c ContainerConfig) ValidateCredentialBindings() error {
	seen := make(map[string]bool, len(c.Credentials))
	for _, b := range c.Credentials {
		if strings.TrimSpace(b.Service) == "" {
			return fmt.Errorf("containers.credentials: a service name must not be empty")
		}
		if b.Secret == (SecretRef{}) {
			return fmt.Errorf("containers.credentials: service %q names no secret", b.Service)
		}
		key := credentialOrg(b.Org) + "\x00" + b.Service
		if seen[key] {
			return fmt.Errorf("containers.credentials: service %q is bound more than once for org %q", b.Service, b.Org)
		}
		seen[key] = true
	}
	return nil
}

// AgentProfile is a named agent execution environment. A workflow naming an
// unknown profile parks at dispatch.
type AgentProfile struct {
	// Image is the container image; empty means [containers].image.
	Image string `toml:"image" yaml:"image"`
	// Tools allowlists the tools archie adds to the agent (MCP servers,
	// repository scripts and skill plugins) by name. Empty allows them all.
	// The agent loop's own file tools are always present, read-only when a
	// step asks for that.
	Tools []string `toml:"tools" yaml:"tools"`
}

// Profile resolves the profile a workflow names: "" is the default profile,
// and an unconfigured name is an error.
func (c ContainerConfig) Profile(name string) (AgentProfile, error) {
	if name == "" {
		return AgentProfile{Image: c.Image}, nil
	}
	p, ok := c.Profiles[name]
	if !ok {
		return AgentProfile{}, fmt.Errorf("agent profile %q is not configured", name)
	}
	if p.Image == "" {
		p.Image = c.Image
	}
	return p, nil
}

// ValidateProfiles rejects a profile with an empty name or an empty tool
// name.
func (c ContainerConfig) ValidateProfiles() error {
	return ValidateAgentProfiles(c.Profiles)
}

// ValidateAgentProfiles validates agent profiles.
func ValidateAgentProfiles(profiles map[string]AgentProfile) error {
	for name, p := range profiles {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("containers.profiles: a profile name must not be empty")
		}
		for _, tool := range p.Tools {
			if strings.TrimSpace(tool) == "" {
				return fmt.Errorf("containers.profiles.%s.tools: a tool name must not be empty", name)
			}
		}
	}
	return nil
}

// Log configures archied's log output. Without File, logs go to stderr only.
type Log struct {
	// File is the log file path. Empty disables file logging. The parent
	// directory is created if missing.
	File string `toml:"file" yaml:"file"`
	// MaxSizeMB rotates the file once it exceeds this size. Zero uses the
	// package default.
	MaxSizeMB int `toml:"max_size_mb" yaml:"max_size_mb"`
	// Keep is how many rotated files to retain. Zero uses the package
	// default.
	Keep int `toml:"keep" yaml:"keep"`
	// Level is "debug", "info", "warn" or "error". Empty means info.
	Level string `toml:"level" yaml:"level"`
	// Quiet suppresses stderr output when a file is configured. Off by
	// default so journald and an interactive terminal still see logs.
	Quiet bool `toml:"quiet" yaml:"quiet"`
}

// Telemetry configures OTLP trace export. An empty Endpoint disables tracing:
// nothing is exported and no tracer provider is installed.
type Telemetry struct {
	// Endpoint is the OTLP/gRPC collector address, host:port.
	Endpoint string `toml:"endpoint" yaml:"endpoint"`
	// Headers are sent with every export, for collector authentication.
	Headers map[string]string `toml:"headers" yaml:"headers"`
	// Insecure exports over plaintext gRPC instead of TLS.
	Insecure bool `toml:"insecure" yaml:"insecure"`
	// CAFile is the PEM bundle that verifies the collector. Empty uses the
	// system roots.
	CAFile string `toml:"ca_file" yaml:"ca_file"`
	// SampleRatio is the fraction of new traces recorded, 0 to 1. A trace
	// started by a caller keeps its caller's decision. Defaulted to 1.
	SampleRatio float64 `toml:"sample_ratio" yaml:"sample_ratio"`
}

// ChatConfig configures conversational front-ends. Empty (Telegram.Token.Key ==
// "") disables chat entirely.
type ChatConfig struct {
	// Operator is the name of the person this deployment assists, shown to the
	// chat agent.
	Operator string `toml:"operator" yaml:"operator"`
	// Workspace is the directory the chat agent's file and shell tools are
	// rooted at. Empty disables those tools entirely, which is the default:
	// they read, write and execute, so the directory must be a deliberate
	// choice rather than whatever the daemon happens to start in.
	Workspace string `toml:"workspace" yaml:"workspace"`
	// UnrestrictedFilesystem lets the chat agent's file tools reach any absolute
	// path. Relative paths still resolve against Workspace. Off by default.
	UnrestrictedFilesystem bool `toml:"unrestricted_filesystem" yaml:"unrestricted_filesystem"`
	// ShowToolCalls shows each completed tool call in chat replies, on every
	// channel. Off by default.
	ShowToolCalls bool `toml:"show_tool_calls" yaml:"show_tool_calls"`
	// MaxSteps caps model/tool round-trips per chat turn. Zero uses the default.
	MaxSteps int            `toml:"max_steps" yaml:"max_steps"`
	Telegram TelegramConfig `toml:"telegram" yaml:"telegram"`
	// RateLimit budgets inbound messages per channel and sender. Off unless set.
	// Seeds the channel-settings resource.
	RateLimit RateLimitConfig `toml:"rate_limit" yaml:"rate_limit"`
}

// RateLimitConfig configures the inbound chat rate limiter. Disabled unless
// both fields are positive.
type RateLimitConfig struct {
	// Window is the rolling interval MaxRequests is budgeted over.
	Window time.Duration `toml:"window" yaml:"window"`
	// MaxRequests is the most inbound messages one sender may send in
	// Window. Zero (the default) disables rate limiting.
	MaxRequests int `toml:"max_requests" yaml:"max_requests"`
}

// Enabled reports whether RateLimit is configured to actually limit
// anything.
func (c RateLimitConfig) Enabled() bool {
	return c.Window > 0 && c.MaxRequests > 0
}

// TelegramConfig configures the Telegram channel. An empty AllowedUserIDs
// answers nobody.
type TelegramConfig struct {
	// AllowedUserIDs lists the Telegram user IDs permitted to talk to the
	// bot. It matches the sender (from.id), not the chat, so adding the
	// bot to a group does not grant that group's members access. Empty
	// denies everyone.
	AllowedUserIDs []int64 `toml:"allowed_user_ids" yaml:"allowed_user_ids"`
	// Token references the bot token from @BotFather through the configured
	// secret engine. Empty disables the Telegram channel.
	Token SecretRef `toml:"token" yaml:"token"`
}

// Notify configures outbound alert deliveries (n8n webhook → email etc.).
type Notify struct {
	// Webhook receives a JSON POST when an operator alert is raised or
	// resolved. Empty disables.
	Webhook string `toml:"webhook" json:"webhook" yaml:"webhook"`
	// MinSeverity is the lowest alert severity delivered: info, warning or
	// action. Empty means warning.
	MinSeverity string `toml:"min_severity" json:"min_severity" yaml:"min_severity"`
	// Secret signs each payload with HMAC-SHA256 in X-Archie-Signature.
	// Empty sends payloads unsigned.
	Secret SecretRef `toml:"secret" json:"-" yaml:"secret"`
}

// Web configures the observability dashboard. Health is archied's own liveness
// surface, always on.
type Health struct {
	// Listen is the address the daemon serves /healthz, /health and
	// /health/detailed on. Defaulted, never empty in a loaded config.
	Listen string `toml:"listen" yaml:"listen"`
	// DependencyTimeout bounds one readiness probe's call to a dependency.
	DependencyTimeout Duration `toml:"dependency_timeout" yaml:"dependency_timeout"`
}

// URL renders Listen as an address a local caller can dial, which is what
// the update watchdog polls after restarting the daemon.
// A wildcard bind is a valid thing to listen on but not to dial, so it
// resolves to localhost, the same substitution the dashboard link makes.
func (h Health) URL() string {
	listen := strings.TrimSpace(h.Listen)
	if listen == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		host, port = "", strings.TrimPrefix(listen, ":")
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// Distribution names the signed artifact sources a new instance starts with.
// Each source is an OCI repository with the base64 ed25519 key it signs
// with; blank pairs are the official sources.
type Distribution struct {
	Releases     string `toml:"releases" yaml:"releases"`
	ReleasesKey  string `toml:"releases_key" yaml:"releases_key"`
	Catalogue    string `toml:"catalogue" yaml:"catalogue"`
	CatalogueKey string `toml:"catalogue_key" yaml:"catalogue_key"`
}

type Web struct {
	// Listen is the dashboard address; "off" disables the web UI.
	// Bind localhost (or a LAN/tailnet address)  --  there is no auth.
	Listen string `toml:"listen" yaml:"listen"`
	// TrustForwardedHeaders uses X-Forwarded-Proto and X-Forwarded-Host for
	// Origin checks. Enable only behind a trusted reverse proxy.
	TrustForwardedHeaders bool `toml:"trust_forwarded_headers" yaml:"trust_forwarded_headers"`
}
