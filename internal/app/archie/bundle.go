package archie

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	cedar "github.com/cedar-policy/cedar-go"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"gopkg.in/yaml.v3"

	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
	"github.com/archie-platform/archie-core/internal/platform/pg"
	"github.com/archie-platform/archie-core/internal/platform/stableid"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs"
)

// BundleSchemaVersion is the schema version written to and accepted by
// promotion bundles. Version 2 added the extension versions a stage ran.
const BundleSchemaVersion = "archie.bundle/v2"

const (
	bundleAdvisoryLockKey = "archie.bundle.owner"
	maxBundlePolicyBytes  = 64 << 10
)

// Bundle is a portable declarative snapshot of an organisation's workflows,
// non-shipped org access policies, judgement rules, and action-type metadata,
// together with the extension versions the exporting stage ran.
type Bundle struct {
	SchemaVersion  string              `yaml:"schema_version"`
	ExportedAt     time.Time           `yaml:"exported_at"`
	Extensions     []BundlePackage     `yaml:"extensions"`
	Workflows      []BundleWorkflow    `yaml:"workflows"`
	AccessPolicies []governance.Policy `yaml:"access_policies"`
	JudgementRules BundleJudgement     `yaml:"judgement_rules"`
	ActionTypes    []BundleActionType  `yaml:"action_types"`
}

// BundlePackage is one extension the exporting stage installed: the version it
// runs by default there and that version's binary digest. Every installed
// package is recorded, not only the ones a workflow names, because an agent
// calls connectors as tools while it runs.
type BundlePackage struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
	Digest  string `yaml:"digest"`
}

// BundleWorkflow is a portable workflow definition without stage-local IDs.
type BundleWorkflow struct {
	Name    string `yaml:"name"`
	Body    string `yaml:"body"`
	Enabled bool   `yaml:"enabled"`
}

// BundleJudgement holds an organisation's Cedar hard rules and change-request rules.
type BundleJudgement struct {
	HardRules     string `yaml:"hard_rules"`
	ChangeRequest string `yaml:"change_request"`
}

// BundleActionType declares action-type metadata without runtime autonomy
// state (no approval counts or autonomy levels), so promotion never resets or
// widens earned autonomy in Staging or Production.
type BundleActionType struct {
	Connector   string `yaml:"connector"`
	Action      string `yaml:"action"`
	TargetKind  string `yaml:"target_kind"`
	Environment string `yaml:"environment"`
	Notes       string `yaml:"notes,omitempty"`
}

// Bindings holds stage-local constraints verified during bundle application.
type Bindings struct {
	Stage             string            `yaml:"stage"`
	AutonomyCeilings  map[string]string `yaml:"autonomy_ceilings,omitempty"`
	AllowedConnectors []string          `yaml:"allowed_connectors,omitempty"`
}

// DiffOp classifies a change between current and desired bundle states.
type DiffOp string

const (
	DiffAdd    DiffOp = "add"
	DiffUpdate DiffOp = "update"
	DiffRemove DiffOp = "remove"
)

// WorkflowChange describes a workflow difference between two bundles.
type WorkflowChange struct {
	Op      DiffOp   `json:"op"`
	Name    string   `json:"name"`
	Details []string `json:"details,omitzero"`
}

// AccessPolicyChange describes a non-shipped org access policy difference.
type AccessPolicyChange struct {
	Op DiffOp `json:"op"`
	ID string `json:"id"`
}

// RuleChange describes a judgement rule set difference.
type RuleChange struct {
	Op   DiffOp `json:"op"`
	Kind string `json:"kind"`
}

// ActionTypeChange describes an action-type metadata difference.
type ActionTypeChange struct {
	Op          DiffOp   `json:"op"`
	Connector   string   `json:"connector"`
	Action      string   `json:"action"`
	TargetKind  string   `json:"target_kind"`
	Environment string   `json:"environment"`
	Details     []string `json:"details,omitzero"`
}

// PackageVersionChange describes a package default-version difference.
type PackageVersionChange struct {
	Op   DiffOp `json:"op"`
	Name string `json:"name"`
	From string `json:"from,omitzero"`
	To   string `json:"to,omitzero"`
}

// BundleDiff describes the changes required to reach a desired Bundle from the
// current Bundle.
type BundleDiff struct {
	Extensions     []PackageVersionChange `json:"extensions,omitzero"`
	Workflows      []WorkflowChange       `json:"workflows,omitzero"`
	AccessPolicies []AccessPolicyChange   `json:"access_policies,omitzero"`
	JudgementRules []RuleChange           `json:"judgement_rules,omitzero"`
	ActionTypes    []ActionTypeChange     `json:"action_types,omitzero"`
}

// Empty reports whether d contains no changes.
func (d BundleDiff) Empty() bool {
	return len(d.Extensions) == 0 &&
		len(d.Workflows) == 0 &&
		len(d.AccessPolicies) == 0 &&
		len(d.JudgementRules) == 0 &&
		len(d.ActionTypes) == 0
}

// Format renders d as a deterministic human-readable summary.
func (d BundleDiff) Format() string {
	if d.Empty() {
		return "no changes\n"
	}
	var b strings.Builder
	for _, c := range d.Extensions {
		fmt.Fprintf(&b, "%s package %s", opSymbol(c.Op), c.Name)
		switch {
		case c.Op == DiffUpdate:
			fmt.Fprintf(&b, " %s -> %s", c.From, c.To)
		case c.To != "":
			fmt.Fprintf(&b, " %s", c.To)
		case c.From != "":
			fmt.Fprintf(&b, " %s", c.From)
		}
		b.WriteByte('\n')
	}
	for _, c := range d.Workflows {
		fmt.Fprintf(&b, "%s workflow %s", opSymbol(c.Op), c.Name)
		if len(c.Details) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(c.Details, ", "))
		}
		b.WriteByte('\n')
	}
	for _, c := range d.AccessPolicies {
		fmt.Fprintf(&b, "%s access_policy %s\n", opSymbol(c.Op), c.ID)
	}
	for _, c := range d.JudgementRules {
		fmt.Fprintf(&b, "%s judgement_rule %s\n", opSymbol(c.Op), c.Kind)
	}
	for _, c := range d.ActionTypes {
		fmt.Fprintf(&b, "%s action_type %s/%s (%s, %s)", opSymbol(c.Op), c.Connector, c.Action, c.TargetKind, c.Environment)
		if len(c.Details) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(c.Details, ", "))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func opSymbol(op DiffOp) string {
	switch op {
	case DiffAdd:
		return "+"
	case DiffUpdate:
		return "~"
	case DiffRemove:
		return "-"
	default:
		return "?"
	}
}

// Canonical returns a sorted copy of b so exports and digests are
// deterministic regardless of input slice order.
func (b Bundle) Canonical() Bundle {
	out := Bundle{
		SchemaVersion:  b.SchemaVersion,
		ExportedAt:     b.ExportedAt,
		Extensions:     slices.Clone(b.Extensions),
		Workflows:      slices.Clone(b.Workflows),
		AccessPolicies: slices.Clone(b.AccessPolicies),
		JudgementRules: b.JudgementRules,
		ActionTypes:    slices.Clone(b.ActionTypes),
	}
	slices.SortFunc(out.Extensions, func(a, c BundlePackage) int {
		return strings.Compare(a.Name, c.Name)
	})
	slices.SortFunc(out.Workflows, func(a, c BundleWorkflow) int {
		return strings.Compare(a.Name, c.Name)
	})
	for i := range out.AccessPolicies {
		if out.AccessPolicies[i].OrgID == "" && out.AccessPolicies[i].Level == governance.LevelOrg {
			out.AccessPolicies[i].OrgID = governance.DefaultOrgID
		}
	}
	slices.SortFunc(out.AccessPolicies, func(a, c governance.Policy) int {
		return strings.Compare(a.ID, c.ID)
	})
	slices.SortFunc(out.ActionTypes, func(a, c BundleActionType) int {
		return compareActionTypeKey(keyForActionType(a), keyForActionType(c))
	})
	return out
}

// Digest returns the canonical SHA-256 digest ("sha256:<hex>") over b's sorted
// portable content, excluding ExportedAt.
func (b Bundle) Digest() (string, error) {
	canon := b.Canonical()
	canon.ExportedAt = time.Time{}
	for i := range canon.Workflows {
		canon.Workflows[i].Body = normaliseBundleText(canon.Workflows[i].Body)
	}
	for i := range canon.AccessPolicies {
		canon.AccessPolicies[i].Text = normaliseBundleText(canon.AccessPolicies[i].Text)
	}
	canon.JudgementRules.HardRules = normaliseBundleText(canon.JudgementRules.HardRules)
	canon.JudgementRules.ChangeRequest = normaliseBundleText(canon.JudgementRules.ChangeRequest)

	raw, err := json.Marshal(canon, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("canonicalise bundle for digest: %w", err)
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func verifyBundleDigest(b Bundle, expect string) error {
	want := normaliseDigest(expect)
	if want == "" {
		return nil
	}
	got, err := b.Digest()
	if err != nil {
		return err
	}
	gotHex := normaliseDigest(got)
	if len(want) != len(gotHex) || subtle.ConstantTimeCompare([]byte(want), []byte(gotHex)) != 1 {
		return fmt.Errorf("bundle digest %s does not match expected %s", got, expect)
	}
	return nil
}

func normaliseDigest(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.TrimPrefix(s, "sha256:")
}

// ParseBundle decodes YAML strictly into a Bundle and validates its schema,
// workflows, access policies, judgement rules, and action types.
func ParseBundle(raw []byte) (Bundle, error) {
	var b Bundle
	if err := decodeStrictYAML(raw, &b); err != nil {
		return Bundle{}, fmt.Errorf("decode bundle: %w", err)
	}
	if err := ValidateBundle(b); err != nil {
		return Bundle{}, err
	}
	return b, nil
}

// ParseBindings decodes YAML strictly into stage Bindings and validates them.
func ParseBindings(raw []byte) (Bindings, error) {
	var b Bindings
	if err := decodeStrictYAML(raw, &b); err != nil {
		return Bindings{}, fmt.Errorf("decode bindings: %w", err)
	}
	if err := ValidateBindings(b); err != nil {
		return Bindings{}, err
	}
	return b, nil
}

func decodeStrictYAML(raw []byte, target any) error {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(target); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("expected a single YAML document")
	}
	return nil
}

// ValidateBundle validates b without touching the database.
func ValidateBundle(b Bundle) error {
	if b.SchemaVersion != BundleSchemaVersion {
		return fmt.Errorf("unsupported bundle schema_version %q (want %q): export the bundle again with this version of archie", b.SchemaVersion, BundleSchemaVersion)
	}
	if err := validateBundleExtensions(b.Extensions); err != nil {
		return err
	}
	if err := validateBundleWorkflows(b.Workflows); err != nil {
		return err
	}
	if err := validateBundlePolicies(b.AccessPolicies); err != nil {
		return err
	}
	if err := validateBundleJudgement(b.JudgementRules); err != nil {
		return err
	}
	return validateBundleActionTypes(b.ActionTypes)
}

// ValidateBundleFile reads and validates bundlePath (and optional bindingsPath)
// completely offline with zero database or network access.
func ValidateBundleFile(bundlePath, bindingsPath string) (Bundle, error) {
	b, err := loadBundleFile(bundlePath)
	if err != nil {
		return Bundle{}, err
	}
	if bindingsPath != "" {
		bindings, err := loadBindingsFile(bindingsPath)
		if err != nil {
			return Bundle{}, err
		}
		if err := ValidateBundleBindings(b, bindings); err != nil {
			return Bundle{}, err
		}
	}
	return b, nil
}

func validateBundleExtensions(packages []BundlePackage) error {
	seen := make(map[string]bool, len(packages))
	for _, p := range packages {
		if strings.TrimSpace(p.Name) == "" || strings.TrimSpace(p.Version) == "" || strings.TrimSpace(p.Digest) == "" {
			return fmt.Errorf("extension %q: name, version and digest are required", p.Name)
		}
		if seen[p.Name] {
			return fmt.Errorf("extension %q: duplicate package in bundle", p.Name)
		}
		seen[p.Name] = true
	}
	return nil
}

func validateBundleWorkflows(workflows []BundleWorkflow) error {
	seen := make(map[string]bool, len(workflows))
	for _, w := range workflows {
		if !stableid.Valid(w.Name) {
			return fmt.Errorf("workflow %q: invalid name (must match %s)", w.Name, stableid.Pattern)
		}
		if seen[w.Name] {
			return fmt.Errorf("workflow %q: duplicate workflow in bundle", w.Name)
		}
		seen[w.Name] = true
		if _, err := runs.ParseDocument(w.Body); err != nil {
			return fmt.Errorf("workflow %q: %w", w.Name, err)
		}
	}
	return nil
}

func validateBundlePolicies(policies []governance.Policy) error {
	engine := governance.NewEngine(nil)
	seen := make(map[string]bool, len(policies))
	for _, p := range policies {
		if p.Level != governance.LevelOrg {
			return fmt.Errorf("access policy %q: level %q is not allowed in bundles (org level only)", p.ID, p.Level)
		}
		if governance.IsShippedPolicy(p) {
			return fmt.Errorf("access policy %q: shipped policy cannot be included in a bundle", p.ID)
		}
		if p.OrgID != "" && p.OrgID != governance.DefaultOrgID {
			return fmt.Errorf("access policy %q: org_id %q does not match %q", p.ID, p.OrgID, governance.DefaultOrgID)
		}
		p.OrgID = governance.DefaultOrgID
		if seen[p.ID] {
			return fmt.Errorf("access policy %q: duplicate policy in bundle", p.ID)
		}
		seen[p.ID] = true
		if err := engine.Validate(p); err != nil {
			return fmt.Errorf("access policy %q: %w", p.ID, err)
		}
	}
	return nil
}

func validateBundleJudgement(rules BundleJudgement) error {
	if err := validateJudgementPolicySet(judgement.KindHardRules, rules.HardRules); err != nil {
		return err
	}
	return validateJudgementPolicySet(judgement.KindChangeRequest, rules.ChangeRequest)
}

func validateJudgementPolicySet(kind, body string) error {
	if len(body) > maxBundlePolicyBytes {
		return fmt.Errorf("judgement %s: exceeds maximum size of %d bytes", kind, maxBundlePolicyBytes)
	}
	if strings.TrimSpace(body) == "" {
		return nil
	}
	list, err := cedar.NewPolicyListFromBytes(kind, []byte(body))
	if err != nil {
		return fmt.Errorf("judgement %s: %w", kind, err)
	}
	want := cedar.Forbid
	wantName := "forbid"
	if kind == judgement.KindChangeRequest {
		want = cedar.Permit
		wantName = "permit"
	}
	seen := make(map[string]bool, len(list))
	for i, pol := range list {
		id := string(pol.Annotations()["id"])
		switch {
		case id == "":
			return fmt.Errorf("judgement %s: policy %d needs an @id annotation", kind, i+1)
		case pol.Effect() != want:
			return fmt.Errorf("judgement %s: policy %q must be a %s", kind, id, wantName)
		case seen[id]:
			return fmt.Errorf("judgement %s: duplicate policy id %q", kind, id)
		}
		seen[id] = true
	}
	return nil
}

func validateBundleActionTypes(types []BundleActionType) error {
	seen := make(map[actionTypeKey]bool, len(types))
	for _, t := range types {
		if strings.TrimSpace(t.Connector) == "" || strings.TrimSpace(t.Action) == "" {
			return fmt.Errorf("action type %q/%q: connector and action are required", t.Connector, t.Action)
		}
		k := keyForActionType(t)
		if seen[k] {
			return fmt.Errorf("action type %s/%s (%s, %s): duplicate entry in bundle", t.Connector, t.Action, t.TargetKind, t.Environment)
		}
		seen[k] = true
	}
	return nil
}

// ValidateBindings checks stage-local bindings configuration.
func ValidateBindings(b Bindings) error {
	for k, rawLevel := range b.AutonomyCeilings {
		var lvl judgement.Level
		if err := lvl.UnmarshalText([]byte(rawLevel)); err != nil {
			return fmt.Errorf("autonomy_ceilings[%q]: %w", k, err)
		}
	}
	return nil
}

// ValidateBundleBindings verifies that b satisfies stage-local bindings
// constraints, refusing any workflow referencing a disallowed connector.
func ValidateBundleBindings(b Bundle, bindings Bindings) error {
	if err := ValidateBindings(bindings); err != nil {
		return err
	}
	if bindings.AllowedConnectors == nil {
		return nil
	}
	allowed := make(map[string]bool, len(bindings.AllowedConnectors))
	for _, c := range bindings.AllowedConnectors {
		allowed[c] = true
	}
	for _, w := range b.Workflows {
		doc, err := runs.ParseDocument(w.Body)
		if err != nil {
			return fmt.Errorf("workflow %q: %w", w.Name, err)
		}
		connectors, err := workflowConnectors(doc.Steps)
		if err != nil {
			return fmt.Errorf("workflow %q: %w", w.Name, err)
		}
		for _, c := range connectors {
			if !allowed[c] {
				return fmt.Errorf("workflow %q references connector %q, which is not in stage %q allowed_connectors", w.Name, c, bindings.Stage)
			}
		}
	}
	return nil
}

func workflowConnectors(steps []runs.Step) ([]string, error) {
	var out []string
	err := walkWorkflowSteps(steps, func(step runs.Step) error {
		c, err := stepConnectorName(step)
		if err != nil {
			return err
		}
		if c != "" && !slices.Contains(out, c) {
			out = append(out, c)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

func walkWorkflowSteps(steps []runs.Step, visit func(runs.Step) error) error {
	for _, step := range steps {
		if err := visit(step); err != nil {
			return err
		}
		for _, branch := range step.Parallel {
			if err := walkWorkflowSteps(branch, visit); err != nil {
				return err
			}
		}
		if step.Switch == nil {
			continue
		}
		for _, branch := range step.Switch.Cases {
			if err := walkWorkflowSteps(branch, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

func stepConnectorName(step runs.Step) (string, error) {
	switch step.Type {
	case "connector.action":
		var s struct {
			Connector string `yaml:"connector"`
		}
		if err := step.Settings.Decode(&s); err != nil {
			return "", fmt.Errorf("decode connector.action settings: %w", err)
		}
		return strings.TrimSpace(s.Connector), nil
	case "message.send":
		var s struct {
			Channel string `yaml:"channel"`
		}
		if err := step.Settings.Decode(&s); err != nil {
			return "", fmt.Errorf("decode message.send settings: %w", err)
		}
		return strings.TrimSpace(s.Channel), nil
	default:
		return "", nil
	}
}

type actionTypeKey struct {
	connector   string
	action      string
	targetKind  string
	environment string
}

func keyForActionType(t BundleActionType) actionTypeKey {
	return actionTypeKey{
		connector:   t.Connector,
		action:      t.Action,
		targetKind:  t.TargetKind,
		environment: t.Environment,
	}
}

func compareActionTypeKey(a, b actionTypeKey) int {
	for _, pair := range [][2]string{
		{a.connector, b.connector},
		{a.action, b.action},
		{a.targetKind, b.targetKind},
		{a.environment, b.environment},
	} {
		if c := strings.Compare(pair[0], pair[1]); c != 0 {
			return c
		}
	}
	return 0
}

// DiffBundle compares current and desired deterministically across extension
// versions, workflows, access policies, judgement rules, and action types.
func DiffBundle(current, desired Bundle) BundleDiff {
	return BundleDiff{
		Extensions:     diffExtensions(current.Extensions, desired.Extensions),
		Workflows:      diffWorkflows(current.Workflows, desired.Workflows),
		AccessPolicies: diffAccessPolicies(current.AccessPolicies, desired.AccessPolicies),
		JudgementRules: diffJudgementRules(current.JudgementRules, desired.JudgementRules),
		ActionTypes:    diffActionTypes(current.ActionTypes, desired.ActionTypes),
	}
}

func diffExtensions(current, desired []BundlePackage) []PackageVersionChange {
	curMap := make(map[string]string, len(current))
	for _, p := range current {
		curMap[p.Name] = p.Version
	}
	desMap := make(map[string]string, len(desired))
	for _, p := range desired {
		desMap[p.Name] = p.Version
	}
	var out []PackageVersionChange
	for _, name := range unionKeys(curMap, desMap) {
		curVer, inCur := curMap[name]
		desVer, inDes := desMap[name]
		switch {
		case !inCur && inDes:
			out = append(out, PackageVersionChange{Op: DiffAdd, Name: name, To: desVer})
		case inCur && !inDes:
			out = append(out, PackageVersionChange{Op: DiffRemove, Name: name, From: curVer})
		case curVer != desVer:
			out = append(out, PackageVersionChange{Op: DiffUpdate, Name: name, From: curVer, To: desVer})
		}
	}
	return out
}

func diffWorkflows(current, desired []BundleWorkflow) []WorkflowChange {
	curMap := make(map[string]BundleWorkflow, len(current))
	for _, w := range current {
		curMap[w.Name] = w
	}
	desMap := make(map[string]BundleWorkflow, len(desired))
	for _, w := range desired {
		desMap[w.Name] = w
	}
	names := unionKeys(curMap, desMap)
	var out []WorkflowChange
	for _, name := range names {
		c, inCur := curMap[name]
		d, inDes := desMap[name]
		switch {
		case !inCur && inDes:
			out = append(out, WorkflowChange{Op: DiffAdd, Name: name})
		case inCur && !inDes:
			out = append(out, WorkflowChange{Op: DiffRemove, Name: name})
		default:
			var details []string
			if normaliseBundleText(c.Body) != normaliseBundleText(d.Body) {
				details = append(details, "body")
			}
			if c.Enabled != d.Enabled {
				details = append(details, "enabled")
			}
			if len(details) > 0 {
				out = append(out, WorkflowChange{Op: DiffUpdate, Name: name, Details: details})
			}
		}
	}
	return out
}

func diffAccessPolicies(current, desired []governance.Policy) []AccessPolicyChange {
	curMap := make(map[string]governance.Policy, len(current))
	for _, p := range current {
		curMap[p.ID] = p
	}
	desMap := make(map[string]governance.Policy, len(desired))
	for _, p := range desired {
		desMap[p.ID] = p
	}
	ids := unionKeys(curMap, desMap)
	var out []AccessPolicyChange
	for _, id := range ids {
		c, inCur := curMap[id]
		d, inDes := desMap[id]
		switch {
		case !inCur && inDes:
			out = append(out, AccessPolicyChange{Op: DiffAdd, ID: id})
		case inCur && !inDes:
			out = append(out, AccessPolicyChange{Op: DiffRemove, ID: id})
		case normaliseBundleText(c.Text) != normaliseBundleText(d.Text):
			out = append(out, AccessPolicyChange{Op: DiffUpdate, ID: id})
		}
	}
	return out
}

func diffJudgementRules(current, desired BundleJudgement) []RuleChange {
	pairs := []struct {
		kind string
		cur  string
		des  string
	}{
		{kind: judgement.KindHardRules, cur: normaliseBundleText(current.HardRules), des: normaliseBundleText(desired.HardRules)},
		{kind: judgement.KindChangeRequest, cur: normaliseBundleText(current.ChangeRequest), des: normaliseBundleText(desired.ChangeRequest)},
	}
	var out []RuleChange
	for _, pair := range pairs {
		if pair.cur == pair.des {
			continue
		}
		op := DiffUpdate
		switch {
		case pair.cur == "" && pair.des != "":
			op = DiffAdd
		case pair.cur != "" && pair.des == "":
			op = DiffRemove
		}
		out = append(out, RuleChange{Op: op, Kind: pair.kind})
	}
	return out
}

func diffActionTypes(current, desired []BundleActionType) []ActionTypeChange {
	curMap := make(map[actionTypeKey]BundleActionType, len(current))
	for _, t := range current {
		curMap[keyForActionType(t)] = t
	}
	desMap := make(map[actionTypeKey]BundleActionType, len(desired))
	for _, t := range desired {
		desMap[keyForActionType(t)] = t
	}
	keys := make([]actionTypeKey, 0, len(curMap)+len(desMap))
	seen := make(map[actionTypeKey]bool, len(curMap)+len(desMap))
	for k := range curMap {
		seen[k] = true
		keys = append(keys, k)
	}
	for k := range desMap {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, compareActionTypeKey)
	var out []ActionTypeChange
	for _, k := range keys {
		c, inCur := curMap[k]
		d, inDes := desMap[k]
		switch {
		case !inCur && inDes:
			out = append(out, ActionTypeChange{
				Op: DiffAdd, Connector: k.connector, Action: k.action,
				TargetKind: k.targetKind, Environment: k.environment,
			})
		case inCur && !inDes:
			out = append(out, ActionTypeChange{
				Op: DiffRemove, Connector: k.connector, Action: k.action,
				TargetKind: k.targetKind, Environment: k.environment,
			})
		case strings.TrimSpace(c.Notes) != strings.TrimSpace(d.Notes):
			out = append(out, ActionTypeChange{
				Op: DiffUpdate, Connector: k.connector, Action: k.action,
				TargetKind: k.targetKind, Environment: k.environment,
				Details: []string{"notes"},
			})
		}
	}
	return out
}

func unionKeys[V any](a, b map[string]V) []string {
	keys := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for k := range a {
		seen[k] = true
		keys = append(keys, k)
	}
	for k := range b {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

func normaliseBundleText(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

// ExportBundle reads the current declarative state from the database and
// writes it as deterministic YAML to outPath (or stdout when outPath is empty or "-").
func ExportBundle(ctx context.Context, configPath, outPath string) error {
	db, err := openVerifiedRuntimeDB(ctx, configPath)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	bundle, err := readBundle(ctx, db)
	if err != nil {
		return err
	}
	bundle.ExportedAt = time.Now().UTC()
	raw, err := yaml.Marshal(bundle.Canonical())
	if err != nil {
		return fmt.Errorf("marshal bundle: %w", err)
	}
	if outPath == "" || outPath == "-" {
		_, err := os.Stdout.Write(raw)
		return err
	}
	return writeFileAtomic(outPath, raw)
}

// DiffBundleFile validates the bundle at bundlePath and compares it against the
// current database state.
func DiffBundleFile(ctx context.Context, configPath, bundlePath string) (BundleDiff, error) {
	desired, err := loadBundleFile(bundlePath)
	if err != nil {
		return BundleDiff{}, err
	}
	db, err := openVerifiedRuntimeDB(ctx, configPath)
	if err != nil {
		return BundleDiff{}, err
	}
	defer func() { _ = db.Close() }()

	current, err := readBundle(ctx, db)
	if err != nil {
		return BundleDiff{}, err
	}
	return DiffBundle(current, desired), nil
}

// ApplyBundle validates bundlePath (and optional bindingsPath) before opening a
// transaction, applies declarative changes atomically while preserving existing
// earned-autonomy counters and credentials, and writes a JSON audit log.
func ApplyBundle(ctx context.Context, configPath, bundlePath, bindingsPath string, dryRun bool) (BundleDiff, error) {
	return ApplyBundlePinned(ctx, configPath, bundlePath, bindingsPath, "", dryRun)
}

// ApplyBundlePinned validates bundlePath, optional bindingsPath, and optional
// expected SHA-256 digest before opening a transaction, then applies changes
// atomically.
func ApplyBundlePinned(ctx context.Context, configPath, bundlePath, bindingsPath, expectDigest string, dryRun bool) (BundleDiff, error) {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "archie", "version", buildinfo.Version)

	desired, err := ValidateBundleFile(bundlePath, bindingsPath)
	if err != nil {
		return BundleDiff{}, err
	}
	if err := verifyBundleDigest(desired, expectDigest); err != nil {
		return BundleDiff{}, err
	}
	var stage string
	if bindingsPath != "" {
		bindings, err := loadBindingsFile(bindingsPath)
		if err != nil {
			return BundleDiff{}, err
		}
		stage = bindings.Stage
	}

	db, err := openVerifiedRuntimeDB(ctx, configPath)
	if err != nil {
		return BundleDiff{}, err
	}
	defer func() { _ = db.Close() }()

	return applyBundleDB(ctx, db, log, desired, stage, dryRun)
}

func applyBundleDB(ctx context.Context, db *sqlx.DB, log *slog.Logger, desired Bundle, stage string, dryRun bool) (BundleDiff, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return BundleDiff{}, fmt.Errorf("begin bundle transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, bundleAdvisoryLockKey); err != nil {
		return BundleDiff{}, fmt.Errorf("acquire bundle lock: %w", err)
	}

	current, err := readBundle(ctx, tx)
	if err != nil {
		return BundleDiff{}, err
	}
	diff := DiffBundle(current, desired)
	// The versions the bundle records are refused before the first write, so a
	// refusal leaves both the declarative state and the defaults as they were.
	if err := applyExtensions(ctx, txExtensions{q: tx}, desired.Extensions, dryRun); err != nil {
		return BundleDiff{}, err
	}
	if !dryRun && !diff.Empty() {
		if err := applyBundleTx(ctx, tx, desired); err != nil {
			return BundleDiff{}, err
		}
		if err := tx.Commit(); err != nil {
			return BundleDiff{}, fmt.Errorf("commit bundle: %w", err)
		}
		digest, _ := desired.Digest()
		audit.Emit(ctx, audit.NewModule(db, log, orgID), log, audit.Event{
			Category:     "promotion",
			Action:       "bundle.apply",
			ActorID:      governance.CallerID(ctx),
			ResourceKind: "bundle",
			ResourceID:   digest,
			Outcome:      "success",
			Detail: map[string]any{
				"stage":                   stage,
				"extensions_changed":      len(diff.Extensions),
				"workflows_changed":       len(diff.Workflows),
				"access_policies_changed": len(diff.AccessPolicies),
				"judgement_rules_changed": len(diff.JudgementRules),
				"action_types_changed":    len(diff.ActionTypes),
			},
		})
	}

	logBundleApply(ctx, log, stage, dryRun, diff)
	return diff, nil
}

func openVerifiedRuntimeDB(ctx context.Context, configPath string) (*sqlx.DB, error) {
	dbURL, err := LoadRuntimeDBConfig(configPath)
	if err != nil {
		return nil, err
	}
	db, err := pg.Open(ctx, dbURL)
	if err != nil {
		return nil, err
	}
	if err := pg.VerifySchema(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func loadBundleFile(path string) (Bundle, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // operator-supplied bundle path
	if err != nil {
		return Bundle{}, fmt.Errorf("read bundle %s: %w", path, err)
	}
	return ParseBundle(raw)
}

func loadBindingsFile(path string) (Bindings, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // operator-supplied bindings path
	if err != nil {
		return Bindings{}, fmt.Errorf("read bindings %s: %w", path, err)
	}
	return ParseBindings(raw)
}

func readBundle(ctx context.Context, q sqlx.QueryerContext) (Bundle, error) {
	workflows, err := readWorkflows(ctx, q, orgID)
	if err != nil {
		return Bundle{}, err
	}
	policies, err := readOrgPolicies(ctx, q, string(governance.DefaultOrgID))
	if err != nil {
		return Bundle{}, err
	}
	hardRules, err := readPolicySetBody(ctx, q, orgID, judgement.KindHardRules)
	if err != nil {
		return Bundle{}, err
	}
	changeRules, err := readPolicySetBody(ctx, q, orgID, judgement.KindChangeRequest)
	if err != nil {
		return Bundle{}, err
	}
	actionTypes, err := readActionTypes(ctx, q, orgID)
	if err != nil {
		return Bundle{}, err
	}
	extensions, err := readBundleExtensions(ctx, q)
	if err != nil {
		return Bundle{}, err
	}
	return Bundle{
		SchemaVersion:  BundleSchemaVersion,
		Extensions:     extensions,
		Workflows:      workflows,
		AccessPolicies: policies,
		JudgementRules: BundleJudgement{HardRules: hardRules, ChangeRequest: changeRules},
		ActionTypes:    actionTypes,
	}.Canonical(), nil
}

// readBundleExtensions reads the default version and digest of every installed
// package, so a bundle records the extensions this stage runs even when no
// workflow names them.
func readBundleExtensions(ctx context.Context, q sqlx.QueryerContext) ([]BundlePackage, error) {
	versions, err := connectors.Versions(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]BundlePackage, 0, len(versions))
	for _, v := range versions {
		if v.Default {
			out = append(out, BundlePackage{Name: v.Name, Version: v.Version, Digest: v.Digest})
		}
	}
	return out, nil
}

type dbWorkflowRow struct {
	ID      uuid.UUID `db:"id"`
	Name    string    `db:"name"`
	Enabled bool      `db:"enabled"`
	Version int       `db:"version"`
	Body    []byte    `db:"body"`
}

func readWorkflows(ctx context.Context, q sqlx.QueryerContext, org string) ([]BundleWorkflow, error) {
	var rows []dbWorkflowRow
	if err := sqlx.SelectContext(ctx, q, &rows, `
		SELECT DISTINCT ON (a.name) a.id, a.name, a.active AS enabled, v.version, v.body
		FROM proposals.artefacts a
		JOIN proposals.artefact_versions v ON v.artefact_id = a.id
		WHERE a.org_id = $1 AND a.kind = $2 AND a.retired_at IS NULL
		ORDER BY a.name, v.version DESC`, org, artefacts.KindWorkflow); err != nil {
		return nil, fmt.Errorf("read workflows: %w", err)
	}
	out := make([]BundleWorkflow, 0, len(rows))
	for _, r := range rows {
		var body runs.WorkflowBody
		if err := json.Unmarshal(r.Body, &body); err != nil {
			return nil, fmt.Errorf("decode workflow %q: %w", r.Name, err)
		}
		out = append(out, BundleWorkflow{Name: r.Name, Body: body.YAML, Enabled: r.Enabled})
	}
	return out, nil
}

type dbPolicyRow struct {
	Level       string `db:"level"`
	OrgID       string `db:"org_id"`
	WorkspaceID string `db:"workspace_id"`
	ObjectKind  string `db:"object_kind"`
	ObjectID    string `db:"object_id"`
	PolicyID    string `db:"policy_id"`
	Text        string `db:"text"`
}

func (r dbPolicyRow) toPolicy() governance.Policy {
	return governance.Policy{
		ID:          r.PolicyID,
		Level:       governance.Level(r.Level),
		OrgID:       governance.OrgID(r.OrgID),
		WorkspaceID: governance.WorkspaceID(r.WorkspaceID),
		ObjectKind:  governance.ResourceKind(r.ObjectKind),
		ObjectID:    r.ObjectID,
		Text:        r.Text,
	}
}

func readOrgPolicies(ctx context.Context, q sqlx.QueryerContext, govOrg string) ([]governance.Policy, error) {
	var rows []dbPolicyRow
	if err := sqlx.SelectContext(ctx, q, &rows, `
		SELECT level, org_id, workspace_id, object_kind, object_id, policy_id, text
		FROM governance.access_policies
		WHERE level = 'org' AND org_id = $1
		ORDER BY policy_id`, govOrg); err != nil {
		return nil, fmt.Errorf("read access policies: %w", err)
	}
	out := make([]governance.Policy, 0, len(rows))
	for _, r := range rows {
		p := r.toPolicy()
		if governance.IsShippedPolicy(p) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func readPolicySetBody(ctx context.Context, q sqlx.QueryerContext, org, kind string) (string, error) {
	var body string
	err := sqlx.GetContext(ctx, q, &body, `
		SELECT body FROM judgement.policy_sets
		WHERE org_id = $1 AND kind = $2
		ORDER BY version DESC LIMIT 1`, org, kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read judgement %s: %w", kind, err)
	}
	return body, nil
}

type dbActionTypeRow struct {
	Connector   string `db:"connector"`
	Action      string `db:"action"`
	TargetKind  string `db:"target_kind"`
	Environment string `db:"environment"`
}

func readActionTypes(ctx context.Context, q sqlx.QueryerContext, org string) ([]BundleActionType, error) {
	var rows []dbActionTypeRow
	if err := sqlx.SelectContext(ctx, q, &rows, `
		SELECT connector, action, target_kind, environment
		FROM judgement.action_types
		WHERE org_id = $1
		ORDER BY connector, action, target_kind, environment`, org); err != nil {
		return nil, fmt.Errorf("read action types: %w", err)
	}
	out := make([]BundleActionType, 0, len(rows))
	for _, r := range rows {
		out = append(out, BundleActionType{
			Connector:   r.Connector,
			Action:      r.Action,
			TargetKind:  r.TargetKind,
			Environment: r.Environment,
		})
	}
	return out, nil
}

func applyBundleTx(ctx context.Context, tx *sqlx.Tx, desired Bundle) error {
	if err := applyWorkflowsTx(ctx, tx, orgID, desired.Workflows); err != nil {
		return err
	}
	if err := applyAccessPoliciesTx(ctx, tx, governance.DefaultOrgID, desired.AccessPolicies); err != nil {
		return err
	}
	if err := applyJudgementRulesTx(ctx, tx, orgID, desired.JudgementRules); err != nil {
		return err
	}
	return applyActionTypesTx(ctx, tx, orgID, desired.ActionTypes)
}

type liveWorkflowMeta struct {
	ID      uuid.UUID `db:"id"`
	Name    string    `db:"name"`
	Enabled bool      `db:"enabled"`
}

func applyWorkflowsTx(ctx context.Context, tx *sqlx.Tx, org string, workflows []BundleWorkflow) error {
	var live []liveWorkflowMeta
	if err := tx.SelectContext(ctx, &live, `
		SELECT id, name, active AS enabled FROM proposals.artefacts
		WHERE org_id = $1 AND kind = $2 AND retired_at IS NULL`, org, artefacts.KindWorkflow); err != nil {
		return fmt.Errorf("list workflows: %w", err)
	}
	byName := make(map[string]liveWorkflowMeta, len(live)+len(workflows))
	for _, w := range live {
		byName[w.Name] = w
	}
	for _, w := range workflows {
		if _, ok := byName[w.Name]; ok {
			continue
		}
		id := uuid.New()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO proposals.artefacts (id, org_id, scope, kind, name, owner, purpose, active)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			id, org, artefacts.ScopeOrg, artefacts.KindWorkflow, w.Name,
			string(governance.SystemID), "Managed by configuration bundle", w.Enabled); err != nil {
			return fmt.Errorf("create workflow %q: %w", w.Name, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO runs.workflows (id, org_id) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`,
			id, org); err != nil {
			return fmt.Errorf("create workflow kind row %q: %w", w.Name, err)
		}
		byName[w.Name] = liveWorkflowMeta{ID: id, Name: w.Name, Enabled: w.Enabled}
	}

	var latest []dbWorkflowRow
	if err := tx.SelectContext(ctx, &latest, `
		SELECT DISTINCT ON (a.name) a.id, a.name, a.active AS enabled, v.version, v.body
		FROM proposals.artefacts a
		JOIN proposals.artefact_versions v ON v.artefact_id = a.id
		WHERE a.org_id = $1 AND a.kind = $2 AND a.retired_at IS NULL
		ORDER BY a.name, v.version DESC`, org, artefacts.KindWorkflow); err != nil {
		return fmt.Errorf("read workflow versions: %w", err)
	}
	latestByName := make(map[string]dbWorkflowRow, len(latest))
	for _, r := range latest {
		latestByName[r.Name] = r
	}
	for _, w := range workflows {
		if err := applyOneWorkflowTx(ctx, tx, org, w, byName, latestByName[w.Name]); err != nil {
			return err
		}
	}
	return nil
}

func applyOneWorkflowTx(ctx context.Context, tx *sqlx.Tx, org string, w BundleWorkflow, byName map[string]liveWorkflowMeta, latest dbWorkflowRow) error {
	meta := byName[w.Name]
	doc, err := runs.ParseDocument(w.Body)
	if err != nil {
		return fmt.Errorf("workflow %q: %w", w.Name, err)
	}
	calls, err := resolveWorkflowCalls(doc.Steps, byName)
	if err != nil {
		return fmt.Errorf("workflow %q: %w", w.Name, err)
	}
	var prev runs.WorkflowBody
	if len(latest.Body) > 0 {
		if err := json.Unmarshal(latest.Body, &prev); err != nil {
			return fmt.Errorf("workflow %q body: %w", w.Name, err)
		}
	}
	if latest.Version == 0 || normaliseBundleText(prev.YAML) != normaliseBundleText(w.Body) || !maps.Equal(prev.Calls, calls) {
		bodyRaw, err := json.Marshal(runs.WorkflowBody{YAML: w.Body, Calls: calls}, json.Deterministic(true))
		if err != nil {
			return fmt.Errorf("workflow %q encode body: %w", w.Name, err)
		}
		sum := sha256.Sum256(bodyRaw)
		nextVersion := latest.Version + 1
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO proposals.artefact_versions (artefact_id, version, body, digest, author_id)
			VALUES ($1, $2, $3, $4, $5)`,
			meta.ID, nextVersion, bodyRaw, sum[:], string(governance.SystemID)); err != nil {
			return fmt.Errorf("publish workflow %q: %w", w.Name, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE proposals.artefacts SET current_version = $3, updated_at = now()
			WHERE org_id = $1 AND id = $2 AND retired_at IS NULL`,
			org, meta.ID, nextVersion); err != nil {
			return fmt.Errorf("update workflow %q version: %w", w.Name, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM proposals.artefact_drafts WHERE artefact_id = $1`, meta.ID); err != nil {
			return fmt.Errorf("discard draft for %q: %w", w.Name, err)
		}
	}
	if meta.Enabled != w.Enabled {
		if _, err := tx.ExecContext(ctx, `
			UPDATE proposals.artefacts SET active = $3, updated_at = now()
			WHERE org_id = $1 AND id = $2 AND retired_at IS NULL`,
			org, meta.ID, w.Enabled); err != nil {
			return fmt.Errorf("update workflow %q enabled: %w", w.Name, err)
		}
	}
	return nil
}

func resolveWorkflowCalls(steps []runs.Step, byName map[string]liveWorkflowMeta) (map[string]uuid.UUID, error) {
	calls := make(map[string]uuid.UUID)
	err := walkWorkflowSteps(steps, func(s runs.Step) error {
		for _, target := range stepWorkflowTargets(s) {
			meta, ok := byName[target]
			if !ok {
				return fmt.Errorf("references unknown workflow %q", target)
			}
			calls[target] = meta.ID
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return calls, nil
}

func stepWorkflowTargets(s runs.Step) []string {
	if s.Type != "workflow.call" && s.Type != "workflow.handoff" && s.Type != "workflow.approve" {
		return nil
	}
	var named struct {
		Workflow string `yaml:"workflow"`
		Then     string `yaml:"then"`
	}
	if err := s.Settings.Decode(&named); err != nil {
		return nil
	}
	var targets []string
	for _, target := range []string{named.Workflow, named.Then} {
		if t := strings.TrimSpace(target); t != "" {
			targets = append(targets, t)
		}
	}
	return targets
}

func applyAccessPoliciesTx(ctx context.Context, tx *sqlx.Tx, govOrg governance.OrgID, desired []governance.Policy) error {
	var allRows []dbPolicyRow
	if err := tx.SelectContext(ctx, &allRows, `
		SELECT level, org_id, workspace_id, object_kind, object_id, policy_id, text
		FROM governance.access_policies`); err != nil {
		return fmt.Errorf("read access policies: %w", err)
	}
	candidate, changed := buildPolicyCandidate(govOrg, allRows, desired)
	if !changed {
		return nil
	}
	if err := checkPolicyCandidate(ctx, govOrg, candidate); err != nil {
		return err
	}
	return persistOrgPoliciesTx(ctx, tx, govOrg, desired)
}

func buildPolicyCandidate(govOrg governance.OrgID, allRows []dbPolicyRow, desired []governance.Policy) ([]governance.Policy, bool) {
	curNonShipped := make(map[string]string)
	candidate := make([]governance.Policy, 0, len(allRows)+len(desired))
	for _, r := range allRows {
		p := r.toPolicy()
		if p.Level == governance.LevelOrg && p.OrgID == govOrg && !governance.IsShippedPolicy(p) {
			curNonShipped[p.ID] = normaliseBundleText(p.Text)
			continue
		}
		candidate = append(candidate, p)
	}
	desMap := make(map[string]string, len(desired))
	for _, p := range desired {
		p.OrgID = govOrg
		desMap[p.ID] = normaliseBundleText(p.Text)
		candidate = append(candidate, p)
	}
	return candidate, !maps.Equal(curNonShipped, desMap)
}

func checkPolicyCandidate(ctx context.Context, govOrg governance.OrgID, candidate []governance.Policy) error {
	engine := governance.NewEngine(candidate)
	if problems := engine.Problems(); len(problems) > 0 {
		return fmt.Errorf("access policy %q: %w", problems[0].Policy.ID, problems[0].Err)
	}
	if dec := engine.Authorize(ctx, governance.SharedTokenOwner(), governance.ActionManagePolicies,
		governance.Resource{Kind: governance.KindPolicy, Org: govOrg}, governance.AccessContext{}); !dec.Allowed {
		return governance.ErrPolicyLockout
	}
	return nil
}

func persistOrgPoliciesTx(ctx context.Context, tx *sqlx.Tx, govOrg governance.OrgID, desired []governance.Policy) error {
	keepIDs := shippedOrgPolicyIDList(govOrg)
	for _, p := range desired {
		keepIDs = append(keepIDs, p.ID)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM governance.access_policies
		WHERE level = 'org' AND org_id = $1 AND NOT (policy_id = ANY($2::text[]))`,
		string(govOrg), keepIDs); err != nil {
		return fmt.Errorf("prune removed access policies: %w", err)
	}
	for _, p := range desired {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO governance.access_policies (level, org_id, workspace_id, object_kind, object_id, policy_id, text)
			VALUES ('org', $1, '', '', '', $2, $3)
			ON CONFLICT (level, org_id, workspace_id, object_kind, object_id, policy_id)
			DO UPDATE SET text = EXCLUDED.text, updated_at = now()`,
			string(govOrg), p.ID, p.Text); err != nil {
			return fmt.Errorf("upsert access policy %q: %w", p.ID, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO governance.access_policy_versions (level, org_id, workspace_id, version)
		VALUES ('org', $1, '', 2)
		ON CONFLICT (level, org_id, workspace_id)
		DO UPDATE SET version = governance.access_policy_versions.version + 1, updated_at = now()`, string(govOrg)); err != nil {
		return fmt.Errorf("bump access policy version: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO governance.access_policy_revision (only_row, version) VALUES (true, 1)
		ON CONFLICT (only_row)
		DO UPDATE SET version = governance.access_policy_revision.version + 1, updated_at = now()`); err != nil {
		return fmt.Errorf("bump access policy revision: %w", err)
	}
	return nil
}

func shippedOrgPolicyIDList(govOrg governance.OrgID) []string {
	shipped := governance.ShippedOrgPolicies(govOrg)
	ids := make([]string, 0, len(shipped))
	for _, p := range shipped {
		ids = append(ids, p.ID)
	}
	return ids
}

func applyJudgementRulesTx(ctx context.Context, tx *sqlx.Tx, org string, desired BundleJudgement) error {
	for _, pair := range []struct {
		kind string
		body string
	}{
		{kind: judgement.KindHardRules, body: desired.HardRules},
		{kind: judgement.KindChangeRequest, body: desired.ChangeRequest},
	} {
		current, err := readPolicySetBody(ctx, tx, org, pair.kind)
		if err != nil {
			return err
		}
		if normaliseBundleText(current) == normaliseBundleText(pair.body) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO judgement.policy_sets (id, org_id, kind, version, body, created_by)
			SELECT $1, $2, $3, COALESCE(max(version), 0) + 1, $4, $5
			FROM judgement.policy_sets WHERE org_id = $2 AND kind = $3`,
			uuid.New(), org, pair.kind, pair.body, string(governance.SystemID)); err != nil {
			return fmt.Errorf("store judgement %s: %w", pair.kind, err)
		}
	}
	return nil
}

func applyActionTypesTx(ctx context.Context, tx *sqlx.Tx, org string, types []BundleActionType) error {
	for _, t := range types {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO judgement.action_types (id, org_id, connector, action, target_kind, environment, read_only, level)
			VALUES ($1, $2, $3, $4, $5, $6, false, 'propose_and_wait')
			ON CONFLICT (org_id, connector, action, target_kind, environment) DO NOTHING`,
			uuid.New(), org, t.Connector, t.Action, t.TargetKind, t.Environment); err != nil {
			return fmt.Errorf("ensure action type %s/%s: %w", t.Connector, t.Action, err)
		}
	}
	return nil
}

func logBundleApply(ctx context.Context, log *slog.Logger, stage string, dryRun bool, diff BundleDiff) {
	log.InfoContext(ctx, "bundle apply",
		"audit", true,
		"stage", stage,
		"dry_run", dryRun,
		"empty", diff.Empty(),
		"extensions_changed", len(diff.Extensions),
		"workflows_changed", len(diff.Workflows),
		"access_policies_changed", len(diff.AccessPolicies),
		"judgement_rules_changed", len(diff.JudgementRules),
		"action_types_changed", len(diff.ActionTypes),
	)
}
