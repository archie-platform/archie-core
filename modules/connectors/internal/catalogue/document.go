package catalogue

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// Entry is one extension a catalogue offers, with every version it offers.
type Entry struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	// Contract is the extension contract the binary serves: connector,
	// secretengine or guard.
	Contract string    `json:"contract"`
	Versions []Version `json:"versions"`
}

// Version is one release of an extension: the artifact to fetch, the digest
// that artifact must have, the grants it asks for and the settings it takes.
type Version struct {
	Version string `json:"version"`
	// Artifact is where the binary is fetched from: an https URL, or a path on
	// this host. A relative reference is read from beside the catalogue.
	Artifact string `json:"artifact"`
	// Digest is the hex SHA-256 of the binary, optionally prefixed "sha256:".
	Digest string `json:"digest"`
	// Grants is what the extension asks to use.
	Grants Grants `json:"grants"`
	// Settings are the values an operator enters, so the dashboard can show
	// the form before the extension first runs. The running extension's own
	// declaration is what its settings are checked against.
	Settings []Setting `json:"settings,omitzero"`
	// Released is the release date, YYYY-MM-DD.
	Released string `json:"released,omitempty"`
	// Changes are the release notes.
	Changes []Change `json:"changes,omitempty"`
	// MinArchie is the lowest archie release this version runs on. Empty means any.
	MinArchie string         `json:"min_archie,omitempty"`
	Manifest  jsontext.Value `json:"manifest,omitempty"`
	binary    *ociBinary
}

// Change kinds, in the order release notes list them.
const (
	ChangeAdded    = "added"
	ChangeChanged  = "changed"
	ChangeFixed    = "fixed"
	ChangeSecurity = "security"
	ChangeRemoved  = "removed"
)

var changeKinds = []string{ChangeAdded, ChangeChanged, ChangeFixed, ChangeSecurity, ChangeRemoved}

// Change is one line of a version's release notes.
type Change struct {
	Kind string `json:"kind" enum:"added,changed,fixed,security,removed"`
	Text string `json:"text"`
}

// IsRelease reports whether running is a release version: a plain semantic
// version. A git revision, "dev" or a version with a prerelease suffix such as
// "-dirty" is a development build.
func IsRelease(running string) bool {
	v := canonical(running)
	return semver.IsValid(v) && semver.Prerelease(v) == "" && semver.Build(v) == ""
}

// CompatibleWith reports whether the version runs on the given archie build. A
// development build is compatible with every version.
func (v Version) CompatibleWith(running string) bool {
	if v.MinArchie == "" || !IsRelease(running) {
		return true
	}
	return semver.Compare(canonical(running), canonical(v.MinArchie)) >= 0
}

// Setting is one value an operator enters for an extension to run. Its fields
// match the setting an extension declares when it runs.
type Setting struct {
	Key         string       `json:"key"`
	Label       string       `json:"label"`
	Description string       `json:"description,omitempty"`
	Secret      bool         `json:"secret,omitempty"`
	Required    bool         `json:"required,omitempty"`
	Type        string       `json:"type,omitempty"`
	Options     []string     `json:"options,omitempty"`
	Items       *SettingItem `json:"items,omitempty"`
	Fields      []Setting    `json:"fields,omitempty"`
	Example     string       `json:"example,omitempty"`
	// Default is the value a blank field takes. A secret setting has none.
	Default string `json:"default,omitempty"`
}

// SettingItem is one item in a list. Only its object fields have keys and labels.
type SettingItem struct {
	Type    string       `json:"type,omitempty"`
	Options []string     `json:"options,omitempty"`
	Items   *SettingItem `json:"items,omitempty"`
	Fields  []Setting    `json:"fields,omitempty"`
}

// Document is a signed list of extensions.
type Document struct {
	// IssuedAt orders catalogues: one issued before the newest accepted is
	// refused, so a replayed older catalogue can't pin outdated digests.
	IssuedAt   time.Time `json:"issued_at"`
	Extensions []Entry   `json:"extensions"`
}

// Entry returns the named extension.
func (d Document) Entry(name string) (Entry, bool) {
	for _, e := range d.Extensions {
		if e.Name == name {
			return e, true
		}
	}
	return Entry{}, false
}

// Version returns the named version, or the latest when version is empty.
func (e Entry) Version(version string) (Version, bool) {
	if version == "" {
		return e.Latest()
	}
	for _, v := range e.Versions {
		if v.Version == version {
			return v, true
		}
	}
	return Version{}, false
}

// Latest returns the highest version by semantic version order. A version that
// isn't a semantic version sorts below every one that is.
func (e Entry) Latest() (Version, bool) {
	if len(e.Versions) == 0 {
		return Version{}, false
	}
	best := e.Versions[0]
	for _, v := range e.Versions[1:] {
		if Newer(v.Version, best.Version) {
			best = v
		}
	}
	return best, true
}

// Newer reports whether version a is higher than b by semantic version order,
// with or without a leading "v".
func Newer(a, b string) bool {
	return semver.Compare(canonical(a), canonical(b)) > 0
}

func canonical(v string) string {
	if strings.HasPrefix(v, "v") {
		return v
	}
	return "v" + v
}

var (
	entryName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	hexDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

	// ErrBadSignature means the catalogue was not signed by the configured key.
	ErrBadSignature = errors.New("catalogue signature does not verify")
	// ErrStale means the catalogue is older than the newest one accepted.
	ErrStale = errors.New("catalogue is older than the newest accepted catalogue")
)

// NormalDigest returns the bare lower-case hex of a digest, or an error when it
// is not a SHA-256.
func NormalDigest(digest string) (string, error) {
	d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(digest), "sha256:"))
	if !hexDigest.MatchString(d) {
		return "", errors.New("digest must be a hex SHA-256")
	}
	return d, nil
}

// Normalised checks an entry and returns it with each version's digest and
// grants in their stored form.
func (e Entry) Normalised() (Entry, error) {
	switch {
	case !entryName.MatchString(e.Name):
		return Entry{}, fmt.Errorf("catalogue entry %q: the name is lowercase letters, digits and hyphens", e.Name)
	case e.Contract == "":
		return Entry{}, fmt.Errorf("catalogue entry %q: a contract is required", e.Name)
	case len(e.Versions) == 0:
		return Entry{}, fmt.Errorf("catalogue entry %q: at least one version is required", e.Name)
	}
	seen := make(map[string]bool, len(e.Versions))
	versions := make([]Version, 0, len(e.Versions))
	for _, v := range e.Versions {
		d, err := NormalDigest(v.Digest)
		switch {
		case v.Version == "":
			return Entry{}, fmt.Errorf("catalogue entry %q: a version is required", e.Name)
		case seen[v.Version]:
			return Entry{}, fmt.Errorf("catalogue entry %q: version %s is listed twice", e.Name, v.Version)
		case err != nil:
			return Entry{}, fmt.Errorf("catalogue entry %q %s: %w", e.Name, v.Version, err)
		case v.Artifact == "":
			return Entry{}, fmt.Errorf("catalogue entry %q %s: an artifact is required", e.Name, v.Version)
		}
		if err := v.checkNotes(); err != nil {
			return Entry{}, fmt.Errorf("catalogue entry %q %s: %w", e.Name, v.Version, err)
		}
		if err := useManifest(&v, e.Name, e.Contract); err != nil {
			return Entry{}, fmt.Errorf("catalogue entry %q %s: %w", e.Name, v.Version, err)
		}
		settings, err := normaliseSettings(v.Settings)
		if err != nil {
			return Entry{}, fmt.Errorf("catalogue entry %q %s: %w", e.Name, v.Version, err)
		}
		v.Settings = settings
		seen[v.Version] = true
		v.Digest = d
		v.Grants = v.Grants.Normalised()
		versions = append(versions, v)
	}
	e.Versions = versions
	return e, nil
}

func useManifest(v *Version, name, contract string) error {
	if len(v.Manifest) == 0 {
		return nil
	}
	manifest, grants, settings, err := ScriptMetadata(v.Manifest)
	if err != nil {
		return err
	}
	if manifest.Name != name || manifest.Version != v.Version || scriptContract(manifest) != contract {
		return errors.New("manifest does not match entry")
	}
	v.Grants, v.Settings = grants, settings
	return nil
}

func normaliseSettings(settings []Setting) ([]Setting, error) {
	out := make([]Setting, 0, len(settings))
	seen := make(map[string]string, len(settings))
	for _, setting := range settings {
		if strings.HasSuffix(setting.Key, "_ref") {
			if setting.Secret {
				return nil, fmt.Errorf("secret setting key %q must not end in \"_ref\"", setting.Key)
			}
			return nil, fmt.Errorf("setting key %q is reserved for secret references", setting.Key)
		}
		exposedKey := setting.Key
		if setting.Secret {
			exposedKey += "_ref"
		}
		if previous, duplicate := seen[exposedKey]; duplicate {
			return nil, fmt.Errorf("exposed setting key %q is declared twice (settings %q and %q)", exposedKey, previous, setting.Key)
		}
		seen[exposedKey] = setting.Key

		normalised, err := normaliseSetting(setting, false)
		if err != nil {
			return nil, err
		}
		out = append(out, normalised)
	}
	return out, nil
}

func normaliseSetting(setting Setting, nested bool) (Setting, error) {
	if nested && setting.Secret {
		return Setting{}, fmt.Errorf("setting %q: secrets are supported only at the root setting level", setting.Key)
	}
	if !nested && setting.Secret && !strings.HasSuffix(setting.Key, "_ref") {
		setting.Key += "_ref"
	}
	if setting.Items != nil {
		item, err := normaliseSettingItem(*setting.Items)
		if err != nil {
			return Setting{}, err
		}
		setting.Items = &item
	}
	for i, field := range setting.Fields {
		normalised, err := normaliseSetting(field, true)
		if err != nil {
			return Setting{}, err
		}
		setting.Fields[i] = normalised
	}
	return setting, nil
}

func normaliseSettingItem(item SettingItem) (SettingItem, error) {
	if item.Items != nil {
		nested, err := normaliseSettingItem(*item.Items)
		if err != nil {
			return SettingItem{}, err
		}
		item.Items = &nested
	}
	for i, field := range item.Fields {
		normalised, err := normaliseSetting(field, true)
		if err != nil {
			return SettingItem{}, err
		}
		item.Fields[i] = normalised
	}
	return item, nil
}

// checkNotes checks the release date, release notes and minimum archie release
// a catalogue states for a version.
func (v Version) checkNotes() error {
	if v.Released != "" {
		if _, err := time.Parse(time.DateOnly, v.Released); err != nil {
			return errors.New("released is a date as YYYY-MM-DD")
		}
	}
	if v.MinArchie != "" && !semver.IsValid(canonical(v.MinArchie)) {
		return errors.New("min_archie is a semantic version")
	}
	for _, c := range v.Changes {
		if !slices.Contains(changeKinds, c.Kind) {
			return fmt.Errorf("change kind %q is one of %s", c.Kind, strings.Join(changeKinds, ", "))
		}
		if strings.TrimSpace(c.Text) == "" {
			return errors.New("a change needs text")
		}
	}
	return nil
}

// Verify checks the signature over body and decodes it. The signature is the
// base64 Ed25519 signature of exactly body's bytes. A catalogue without an
// issue time is refused: it could not be ordered against a replay.
func Verify(body, signature []byte, key ed25519.PublicKey) (Document, error) {
	if err := verifySignature(body, signature, key); err != nil {
		return Document{}, err
	}
	var doc Document
	if err := json.Unmarshal(body, &doc, json.RejectUnknownMembers(true)); err != nil {
		return Document{}, fmt.Errorf("catalogue: %w", err)
	}
	return normaliseDocument(doc)
}

func verifySignature(body, signature []byte, key ed25519.PublicKey) error {
	if len(key) != ed25519.PublicKeySize {
		return errors.New("no valid signing key")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(signature)))
	if err != nil || !ed25519.Verify(key, body, sig) {
		return ErrBadSignature
	}
	return nil
}

func normaliseDocument(doc Document) (Document, error) {
	if doc.IssuedAt.IsZero() {
		return Document{}, errors.New("catalogue has no issue time")
	}
	seen := make(map[string]bool, len(doc.Extensions))
	for i, e := range doc.Extensions {
		n, err := e.Normalised()
		if err != nil {
			return Document{}, err
		}
		if seen[n.Name] {
			return Document{}, fmt.Errorf("catalogue entry %q is listed twice", n.Name)
		}
		seen[n.Name] = true
		doc.Extensions[i] = n
	}
	return doc, nil
}

// ParseKey decodes a base64 Ed25519 public key.
func ParseKey(s string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, errors.New("the key is a base64 Ed25519 public key")
	}
	return ed25519.PublicKey(raw), nil
}

// HexDigest is the hex SHA-256 of a binary as a catalogue states it.
func HexDigest(sum []byte) string { return hex.EncodeToString(sum) }
