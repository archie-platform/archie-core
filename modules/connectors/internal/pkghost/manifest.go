// Package pkghost hosts extension packages: a manifest and a script that core
// runs in-process. It reads and validates the manifest when a package is
// accepted and calls the five entry points (intake, resolve, run, tick and
// judge) with exactly what core judged. A package reaches the outside only
// through host functions, which check every call against the manifest's grants.
package pkghost

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// Operation classes.
const (
	ClassAction   = "action"
	ClassLookup   = "lookup"
	ClassDelivery = "delivery"
	ClassSecret   = "secret"
)

// SecretOperation is the operation a secret engine package answers a
// reference with. Core calls it with the reference as its key, so a package
// that serves secrets declares one secret-class operation and names it read.
const SecretOperation = "read"

// Reversibility values an effect may declare.
const (
	UndoneAutomatically = "undone_automatically"
	Recoverable         = "recoverable"
	Irreversible        = "irreversible"
)

// Setting types.
const (
	SettingString  = "string"
	SettingNumber  = "number"
	SettingBoolean = "boolean"
	SettingSelect  = "select"
	SettingList    = "list"
	SettingObject  = "object"
	SettingText    = "text"
)

// ErrInvalid means a manifest, or a script that doesn't match it, was refused
// when the package was accepted.
var ErrInvalid = errors.New("package is invalid")

var (
	nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	// identRE matches operation and event-type identifiers, including dotted forms.
	identRE      = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,62}$`)
	settingKeyRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	// hostRE is a host name, or "*." and a domain for every subdomain of it.
	hostRE = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
)

// Manifest is a package's static declaration and its authority: nothing the
// script does is allowed unless the manifest says so.
type Manifest struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	DisplayName string `json:"display_name,omitzero"`
	Description string `json:"description,omitzero"`
	// Settings are the values an operator enters for an installation.
	Settings []Setting `json:"settings,omitzero"`
	Grants   Grants    `json:"grants,omitzero"`
	// Events are the event types the package's intake and tick may produce.
	Events     []EventType `json:"events,omitzero"`
	Operations []Operation `json:"operations,omitzero"`
	// Capabilities say which optional entry points the script defines.
	Capabilities Capabilities `json:"capabilities,omitzero"`
	// LinkURL is the template of the URL that delivers a link code to the
	// package. It holds {code} once.
	LinkURL string `json:"link_url,omitzero"`
	// Webhook says how core verifies a payload before intake sees it.
	Webhook *Webhook `json:"webhook,omitzero"`
	// KeyFields name the event field paths that identify what a source's events
	// are about, so grouping and withdrawal key on them without manual setup.
	KeyFields []string `json:"key_fields,omitzero"`

	events map[string]*jsonschema.Resolved
	ops    map[string]operation
}

// Setting is one value an operator enters.
type Setting struct {
	Key         string       `json:"key"`
	Label       string       `json:"label"`
	Description string       `json:"description,omitzero"`
	Type        string       `json:"type,omitzero"`
	Secret      bool         `json:"secret,omitzero"`
	Required    bool         `json:"required,omitzero"`
	Options     []string     `json:"options,omitzero"`
	Items       *SettingItem `json:"items,omitzero"`
	Fields      []Setting    `json:"fields,omitzero"`
	Example     string       `json:"example,omitzero"`
	// Default is the value a blank field takes. A secret setting has none.
	Default string `json:"default,omitzero"`
}

// SettingItem is one typed-list item schema; only object children have keys
// and labels.
type SettingItem struct {
	Type    string       `json:"type"`
	Options []string     `json:"options,omitzero"`
	Items   *SettingItem `json:"items,omitzero"`
	Fields  []Setting    `json:"fields,omitzero"`
}

// Grants is everything a package may reach. An empty grant allows nothing.
type Grants struct {
	// Hosts are the hosts fetch may reach, by name or "*.domain". "*" says
	// the hosts are the operator's to accept for each installation, such as
	// the address of the Prometheus server it runs.
	Hosts []string `json:"hosts,omitzero"`
	// Dial lists the targets dial may open a connection to.
	Dial []DialTarget `json:"dial,omitzero"`
	// Secrets are the references secret(ref) may read.
	Secrets []string `json:"secrets,omitzero"`
}

// DialTarget is one host and port dial may reach. Protocol is empty for a raw
// connection, or "ssh", which core runs: the script never holds the key or
// the handshake. In a manifest an ssh target's Host may be "*", meaning any
// host the operator accepts for the installation; the accepted target carries
// the pinned HostKey, an OpenSSH public key line or its SHA256 fingerprint.
type DialTarget struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol,omitzero"`
	HostKey  string `json:"host_key,omitzero"`
}

// ProtocolSSH is the dial protocol core runs for the package.
const ProtocolSSH = "ssh"

// CheckAccepted checks a target an administrator accepts for an installation:
// a concrete host, and for ssh a pinned host key.
func (d DialTarget) CheckAccepted() error { return d.validate(true) }

// Covers reports whether d permits the requested target.
func (d DialTarget) Covers(target DialTarget) bool {
	return d.Protocol == target.Protocol && d.Port == target.Port &&
		(d.Host == target.Host || (d.Protocol == ProtocolSSH && d.Host == "*")) &&
		(d.HostKey == "" || d.HostKey == target.HostKey)
}

// EventType is one event the package may emit and the schema of its fields.
type EventType struct {
	Name   string         `json:"name"`
	Schema jsontext.Value `json:"schema,omitzero"`
}

// Operation is one thing core may ask the package to do.
type Operation struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Class       string         `json:"class"`
	Input       jsontext.Value `json:"input,omitzero"`
	Effect      Effect         `json:"effect"`
	// Idempotent says the package honours the idempotency key, so core may
	// retry the operation.
	Idempotent bool `json:"idempotent,omitzero"`
}

// Effect is what an operation does, declared once for every input. The resolve
// entry point refines it for a concrete input but can't remove what is declared.
type Effect struct {
	ReadOnly bool `json:"read_only,omitzero"`
	// TargetDisposable says an operator-approved catalogue entry considers the
	// operation's resolved targets disposable. Resolve must still identify one.
	TargetDisposable bool   `json:"target_disposable,omitzero"`
	Reversibility    string `json:"reversibility,omitzero"`
	Summary          string `json:"summary,omitzero"`
	PrivilegeChange  bool   `json:"privilege_change,omitzero"`
	SecretAccess     bool   `json:"secret_access,omitzero"`
}

// Capabilities are the optional entry points and facts a package offers.
// Operations always have run, and an action has resolve.
type Capabilities struct {
	// Intake: the package parses webhook payloads. It needs a webhook.
	Intake bool `json:"intake,omitzero"`
	// Tick: core calls the package on a schedule for events it polls.
	Tick bool `json:"tick,omitzero"`
	// Judge: the package is a guard. A guard package declares no operations,
	// events, intake or tick: it answers judge and nothing else.
	Judge bool `json:"judge,omitzero"`
	// Advisory: the guard's verdicts are recorded and set no ceiling, until an
	// evaluation shows its judgement can be relied on.
	Advisory bool `json:"advisory,omitzero"`
	// TargetFacts: a lookup named target_facts tells what the system of
	// record knows about a target.
	TargetFacts bool `json:"target_facts,omitzero"`
}

type operation struct {
	Operation
	input *jsonschema.Resolved
}

// ParseManifest decodes and validates a manifest. A manifest that is invalid
// is refused with the reason, so a package is never accepted half understood.
func ParseManifest(raw []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("%w: manifest: %w", ErrInvalid, err)
	}
	if err := m.validate(); err != nil {
		return nil, fmt.Errorf("%w: manifest: %w", ErrInvalid, err)
	}
	return &m, nil
}

func (m *Manifest) validate() error {
	if !nameRE.MatchString(m.Name) {
		return fmt.Errorf("name %q must be lowercase letters, digits and hyphens", m.Name)
	}
	if m.Version == "" {
		return errors.New("version is required")
	}
	steps := []func() error{
		m.checkSettings, m.checkGrants, m.checkEvents, m.checkOperations, m.checkSecretOperations, m.checkCapabilities, m.checkLinkURL, m.checkKeyFields,
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	if m.Webhook != nil {
		if err := m.Webhook.validate(m.Settings, m.Grants.Secrets); err != nil {
			return fmt.Errorf("webhook: %w", err)
		}
	}
	return nil
}

func (m *Manifest) checkKeyFields() error {
	seen := map[string]bool{}
	for _, path := range m.KeyFields {
		if path == "" || strings.HasPrefix(path, ".") || strings.HasSuffix(path, ".") || strings.Contains(path, "..") {
			return fmt.Errorf("key_fields entry %q is not a field path", path)
		}
		for seg := range strings.SplitSeq(path, ".") {
			if !identRE.MatchString(seg) {
				return fmt.Errorf("key_fields entry %q has invalid segment %q", path, seg)
			}
		}
		if seen[path] {
			return fmt.Errorf("key_fields entry %q is declared twice", path)
		}
		seen[path] = true
	}
	return nil
}

func (m *Manifest) checkSettings() error {
	seen := map[string]bool{}
	exposed := map[string]string{}
	for _, s := range m.Settings {
		if err := validateManifestSetting(s, false); err != nil {
			return err
		}
		if s.Secret && strings.HasSuffix(s.Key, "_ref") {
			return fmt.Errorf("secret setting key %q must not end in \"_ref\"", s.Key)
		}
		if seen[s.Key] {
			return fmt.Errorf("setting %q is declared twice", s.Key)
		}
		seen[s.Key] = true

		apiKey := s.Key
		if s.Secret {
			apiKey += "_ref"
		}
		if previous, dup := exposed[apiKey]; dup {
			return fmt.Errorf("exposed setting key %q is declared twice (settings %q and %q)", apiKey, previous, s.Key)
		}
		if !s.Secret && strings.HasSuffix(s.Key, "_ref") {
			return fmt.Errorf("setting key %q is reserved for secret references", s.Key)
		}
		exposed[apiKey] = s.Key
	}
	return nil
}

func validateManifestItem(item *SettingItem, parent string) error {
	if item.Type == "" {
		return fmt.Errorf("setting %q: an items schema needs a type", parent)
	}
	schema := Setting{Type: item.Type, Options: item.Options, Items: item.Items, Fields: item.Fields}
	if err := validateManifestType(schema); err != nil {
		return fmt.Errorf("setting %q items: %w", parent, err)
	}
	return nil
}

func validateManifestSetting(s Setting, nested bool) error {
	if !settingKeyRE.MatchString(s.Key) {
		return fmt.Errorf("setting key %q must be lower-case letters, digits and underscores", s.Key)
	}
	if s.Label == "" {
		return fmt.Errorf("setting %q needs a label", s.Key)
	}
	if nested && s.Secret {
		return fmt.Errorf("setting %q: secrets are supported only at the root setting level", s.Key)
	}
	if s.Secret && s.Type != "" && s.Type != SettingString {
		return fmt.Errorf("setting %q is secret, so it must be a string", s.Key)
	}
	if s.Required && s.Type == SettingBoolean {
		return fmt.Errorf("setting %q: a boolean cannot be required, false counts as filled", s.Key)
	}
	if s.Default != "" && s.Secret {
		return fmt.Errorf("setting %q: a secret setting has no default, since a package is public", s.Key)
	}
	return validateManifestType(s)
}

func validateManifestType(s Setting) error {
	switch s.Type {
	case "", SettingString, SettingNumber, SettingBoolean, SettingSelect, SettingText, SettingList, SettingObject:
	default:
		return fmt.Errorf("setting %q has unknown type %q", s.Key, s.Type)
	}
	if err := validateManifestOptions(s); err != nil {
		return err
	}
	switch s.Type {
	case SettingList:
		if len(s.Fields) > 0 {
			return fmt.Errorf("setting %q: fields belong to an object setting", s.Key)
		}
		if s.Items == nil {
			return fmt.Errorf("setting %q: a scripted list needs an items schema", s.Key)
		}
		return validateManifestItem(s.Items, s.Key)
	case SettingObject:
		if s.Items != nil {
			return fmt.Errorf("setting %q: items belong to a list setting", s.Key)
		}
		if len(s.Fields) == 0 {
			return fmt.Errorf("setting %q: an object setting needs fields", s.Key)
		}
		return validateManifestFields(s)
	default:
		if s.Items != nil {
			return fmt.Errorf("setting %q: items belong to a list setting", s.Key)
		}
		if len(s.Fields) > 0 {
			return fmt.Errorf("setting %q: fields belong to an object setting", s.Key)
		}
		return nil
	}
}

func validateManifestOptions(s Setting) error {
	if s.Type == SettingSelect {
		if len(s.Options) == 0 {
			return fmt.Errorf("setting %q is a select with no options", s.Key)
		}
		return nil
	}
	if len(s.Options) > 0 {
		return fmt.Errorf("setting %q has options but is not a select", s.Key)
	}
	return nil
}

func validateManifestFields(s Setting) error {
	seen := make(map[string]bool, len(s.Fields))
	for _, field := range s.Fields {
		if err := validateManifestSetting(field, true); err != nil {
			return err
		}
		if seen[field.Key] {
			return fmt.Errorf("setting %q: field %q is declared twice", s.Key, field.Key)
		}
		seen[field.Key] = true
	}
	return nil
}

func (m *Manifest) checkGrants() error {
	for _, h := range m.Grants.Hosts {
		if h != "*" && !hostRE.MatchString(h) {
			return fmt.Errorf("grant host %q must be a host name or *.domain, without scheme or port", h)
		}
	}
	for _, d := range m.Grants.Dial {
		if err := d.validate(false); err != nil {
			return err
		}
	}
	for _, s := range m.Grants.Secrets {
		if !identRE.MatchString(s) {
			return fmt.Errorf("grant secret %q must be a lowercase identifier", s)
		}
	}
	return nil
}

func (m *Manifest) checkEvents() error {
	m.events = make(map[string]*jsonschema.Resolved, len(m.Events))
	for _, e := range m.Events {
		if !identRE.MatchString(e.Name) {
			return fmt.Errorf("event type %q must be a lowercase identifier", e.Name)
		}
		if _, dup := m.events[e.Name]; dup {
			return fmt.Errorf("event type %q is declared twice", e.Name)
		}
		s, err := compile(e.Schema)
		if err != nil {
			return fmt.Errorf("event type %q: %w", e.Name, err)
		}
		m.events[e.Name] = s
	}
	return nil
}

func (m *Manifest) checkOperations() error {
	m.ops = make(map[string]operation, len(m.Operations))
	for _, o := range m.Operations {
		if !identRE.MatchString(o.Name) {
			return fmt.Errorf("operation %q must be a lowercase identifier", o.Name)
		}
		if _, dup := m.ops[o.Name]; dup {
			return fmt.Errorf("operation %q is declared twice", o.Name)
		}
		if err := o.checkEffect(); err != nil {
			return fmt.Errorf("operation %q: %w", o.Name, err)
		}
		s, err := compile(o.Input)
		if err != nil {
			return fmt.Errorf("operation %q: input: %w", o.Name, err)
		}
		m.ops[o.Name] = operation{Operation: o, input: s}
	}
	return nil
}

// checkSecretOperations holds a secret operation to the one name core calls, so
// every package that serves secrets answers the references made to it.
func (m *Manifest) checkSecretOperations() error {
	for _, o := range m.Operations {
		if o.Class == ClassSecret && o.Name != SecretOperation {
			return fmt.Errorf("a secret operation is named %s, not %q", SecretOperation, o.Name)
		}
	}
	return nil
}

// checkEffect refuses an operation whose class, effect and idempotency
// contradict each other, so the declaration can be trusted as one statement.
func (o Operation) checkEffect() error {
	e := o.Effect
	switch o.Class {
	case ClassAction, ClassDelivery:
	case ClassLookup:
		if !e.ReadOnly {
			return errors.New("a lookup is read-only")
		}
	case ClassSecret:
		if !e.ReadOnly || !e.SecretAccess {
			return errors.New("a secret operation is read-only and declares secret_access")
		}
	default:
		return fmt.Errorf("class %q is one of action, lookup, delivery or secret", o.Class)
	}
	if e.TargetDisposable && o.Class != ClassAction {
		return errors.New("target_disposable is for an action")
	}
	if e.ReadOnly && e.Reversibility != "" {
		return errors.New("a read-only operation has no reversibility")
	}
	if !e.ReadOnly && !slices.Contains([]string{UndoneAutomatically, Recoverable, Irreversible}, e.Reversibility) {
		return fmt.Errorf("reversibility %q is one of %s, %s or %s", e.Reversibility, UndoneAutomatically, Recoverable, Irreversible)
	}
	return o.checkIdempotency()
}

func (o Operation) checkIdempotency() error {
	if (o.Class == ClassAction || !o.Effect.ReadOnly) && !o.Idempotent {
		return errors.New("an action or operation with external effects must declare idempotent")
	}
	return nil
}

func (m *Manifest) checkCapabilities() error {
	c := m.Capabilities
	if c.Intake && m.Webhook == nil {
		return errors.New("intake needs a webhook descriptor: core verifies the payload before the package sees it")
	}
	if !c.Intake && m.Webhook != nil {
		return errors.New("a webhook descriptor needs the intake capability")
	}
	if (c.Intake || c.Tick) && len(m.Events) == 0 {
		return errors.New("a package that emits events declares at least one event type")
	}
	if err := m.checkGuard(); err != nil {
		return err
	}
	if c.TargetFacts {
		if o, ok := m.ops["target_facts"]; !ok || o.Class != ClassLookup {
			return errors.New("target_facts needs a lookup operation named target_facts")
		}
	}
	return nil
}

// checkGuard holds a guard package to answering judge and nothing else, so its
// kind is plain from its manifest.
func (m *Manifest) checkGuard() error {
	c := m.Capabilities
	if c.Advisory && !c.Judge {
		return errors.New("advisory is for a guard: set judge too")
	}
	if c.Judge && (len(m.Operations) > 0 || len(m.Events) > 0 || c.Intake || c.Tick || c.TargetFacts) {
		return errors.New("a guard package answers judge and nothing else: it declares no operations, events, intake or tick")
	}
	return nil
}

func (m *Manifest) checkLinkURL() error {
	if m.LinkURL == "" {
		return nil
	}
	if strings.Count(m.LinkURL, "{code}") != 1 {
		return errors.New("link_url holds {code} exactly once")
	}
	u, err := url.Parse(strings.Replace(m.LinkURL, "{code}", "code", 1))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("link_url is an https URL")
	}
	return nil
}

// validate checks a dial target. A manifest may name host "*" for an ssh
// target; a target the operator accepted names a host and pins its key.
func (d DialTarget) validate(accepted bool) error {
	if d.Protocol != "" && d.Protocol != ProtocolSSH {
		return fmt.Errorf("grant dial protocol %q is ssh or empty", d.Protocol)
	}
	if d.Host == "*" {
		if accepted || d.Protocol != ProtocolSSH {
			return errors.New(`grant dial host "*" is for an ssh target in a manifest`)
		}
	} else if !hostRE.MatchString(d.Host) || strings.HasPrefix(d.Host, "*") {
		return fmt.Errorf("grant dial host %q must be a host name", d.Host)
	}
	if d.Port < 1 || d.Port > 65535 {
		return fmt.Errorf("grant dial %s has port %d outside 1 to 65535", d.Host, d.Port)
	}
	if d.Protocol == ProtocolSSH && accepted && d.HostKey == "" {
		return fmt.Errorf("ssh target %s:%d must pin its host key", d.Host, d.Port)
	}
	if d.Protocol != ProtocolSSH && d.HostKey != "" {
		return fmt.Errorf("grant dial %s:%d pins a host key but isn't ssh", d.Host, d.Port)
	}
	return nil
}

// SecretEngine reports whether the manifest declares the operation a secret
// engine package is called through, which is what makes it one.
func (m *Manifest) SecretEngine() bool {
	o, ok := m.ops[SecretOperation]
	return ok && o.Class == ClassSecret
}

// Operation returns the declared operation.
func (m *Manifest) Operation(name string) (Operation, bool) {
	o, ok := m.ops[name]
	return o.Operation, ok
}

// Validate checks the manifest again after it was built in code rather than
// parsed, and prepares its schemas.
func (m *Manifest) Validate() error { return m.validate() }

func compile(raw []byte) (*jsonschema.Resolved, error) {
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	return resolved, nil
}

func validateAgainst(schema *jsonschema.Resolved, raw []byte) error {
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	var instance any
	if err := json.Unmarshal(raw, &instance); err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	return schema.Validate(instance)
}
