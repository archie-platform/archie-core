package connectors

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"

	"filippo.io/age"
	"filippo.io/age/agessh"
	"filippo.io/age/armor"
	"filippo.io/age/plugin"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// Engine resolves the keys a credential field or a secret setting refers to,
// as engine:key. The age engine is compiled into core; a secret engine package
// implements the same interface, and a reference that names an installed one is
// answered by its read operation.
type Engine interface {
	// Name is what a reference names the engine by, such as age in age:API_TOKEN.
	Name() string
	// Resolve returns the value of key, or an error naming the key when the
	// engine holds nothing under it.
	Resolve(ctx context.Context, key string) (string, error)
}

// ErrSecretNotFound means an age engine holds nothing under the key. A secret
// engine package names what it was missing itself.
var ErrSecretNotFound = errors.New("secret engine holds no such key")

// ageEngine resolves a key from an age-encrypted file of "key=value" lines.
// Core holds the identity: it is key material like the one that seals the
// credential store, so the engine needs no extension process and no key ever
// enters a package.
type ageEngine struct {
	file     string
	identity string
	log      *slog.Logger
}

var _ Engine = (*ageEngine)(nil)

// newAgeEngine returns the age engine that reads file and opens it with the
// identity in identityFile. A passphrase-protected identity cannot be used:
// there is nobody to type the passphrase.
func newAgeEngine(file, identityFile string, log *slog.Logger) (*ageEngine, error) {
	if file == "" || identityFile == "" {
		return nil, errors.New("the age engine needs an encrypted file and an identity file")
	}
	return &ageEngine{file: file, identity: identityFile, log: log}, nil
}

func (e *ageEngine) Name() string { return "age" }

// Resolve reads the file on every call, so an operator replaces it without a
// restart.
func (e *ageEngine) Resolve(_ context.Context, key string) (string, error) {
	plain, err := e.decrypt()
	if err != nil {
		return "", fmt.Errorf("secret engine age: %w", err)
	}
	value, ok := ageValue(plain, key)
	if !ok {
		return "", fmt.Errorf("secret engine age: key %q: %w", key, ErrSecretNotFound)
	}
	return value, nil
}

func (e *ageEngine) decrypt() ([]byte, error) {
	keys, err := os.ReadFile(e.identity)
	if err != nil {
		return nil, fmt.Errorf("read identity: %w", err)
	}
	identities, err := e.identities(keys)
	if err != nil {
		return nil, fmt.Errorf("parse identity %s: %w", e.identity, err)
	}
	f, err := os.Open(e.file)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", e.file, err)
	}
	defer func() { _ = f.Close() }()
	r, err := age.Decrypt(f, identities...)
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w", e.file, err)
	}
	plain, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w", e.file, err)
	}
	return plain, nil
}

// identities reads an identity file as the age CLI does: an SSH private key,
// or lines of native age keys and plugin identities such as a hardware key's.
func (e *ageEngine) identities(keys []byte) ([]age.Identity, error) {
	trimmed := bytes.TrimSpace(keys)
	switch {
	case bytes.HasPrefix(trimmed, []byte("-----BEGIN")):
		id, err := agessh.ParseIdentity(trimmed)
		if err != nil {
			return nil, fmt.Errorf("SSH key: %w", err)
		}
		return []age.Identity{id}, nil
	case bytes.HasPrefix(trimmed, []byte("age-encryption.org/")), bytes.HasPrefix(trimmed, []byte(armor.Header)):
		return nil, errors.New("the identity file is passphrase-protected, which the engine cannot unlock")
	}
	var identities []age.Identity
	var native []string
	for line := range strings.SplitSeq(string(trimmed), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "AGE-PLUGIN-"):
			id, err := plugin.NewIdentity(line, pluginUI(e.log))
			if err != nil {
				return nil, fmt.Errorf("plugin identity: %w", err)
			}
			identities = append(identities, id)
		default:
			native = append(native, line)
		}
	}
	if len(native) > 0 {
		ids, err := age.ParseIdentities(strings.NewReader(strings.Join(native, "\n")))
		if err != nil {
			return nil, err
		}
		identities = append(identities, ids...)
	}
	if len(identities) == 0 {
		return nil, errors.New("no identities found")
	}
	return identities, nil
}

// pluginUI answers an age plugin that wants a person: nobody is there. A
// plugin that needs only a touch, such as a hardware key's presence check,
// still works.
func pluginUI(log *slog.Logger) *plugin.ClientUI {
	return &plugin.ClientUI{
		DisplayMessage: func(name, message string) error {
			log.Info("age plugin message", "plugin", name, "message", message)
			return nil
		},
		RequestValue: func(name, prompt string, _ bool) (string, error) {
			return "", fmt.Errorf("age plugin %s asked for input (%q), which the engine cannot give", name, prompt)
		},
		Confirm: func(name, prompt, _, _ string) (bool, error) {
			return false, fmt.Errorf("age plugin %s asked for confirmation (%q), which the engine cannot give", name, prompt)
		},
		WaitTimer: func(name string) { log.Info("age plugin is waiting, likely for a hardware key touch", "plugin", name) },
	}
}

// ageValue finds key in "key=value" lines. Blank lines and "#" comments are
// skipped, a value may hold "=", and an empty value counts as missing.
func ageValue(plain []byte, key string) (string, bool) {
	for line := range strings.SplitSeq(string(plain), "\n") {
		line = strings.TrimSpace(line)
		name, value, ok := strings.Cut(line, "=")
		if line == "" || strings.HasPrefix(line, "#") || !ok || strings.TrimSpace(name) != key {
			continue
		}
		if value = strings.TrimSpace(value); value != "" {
			return value, true
		}
		return "", false
	}
	return "", false
}

// UseAgeEngine registers the age engine, which resolves engine:key references
// from file with the identity in identityFile.
func (m *Module) UseAgeEngine(file, identityFile string) error {
	e, err := newAgeEngine(file, identityFile, m.log)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.builtin == nil {
		m.builtin = map[string]Engine{}
	}
	m.builtin[e.Name()] = e
	return nil
}

// engine returns the compiled secret engine name refers to, or false when
// core serves no engine by that name.
func (m *Module) engine(name string) (Engine, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.builtin[name]
	return e, ok
}

// scriptedEngine answers a reference by calling the read operation a secret
// engine package declares, with the reference as its key.
type scriptedEngine struct {
	name string
	pkg  *pkghost.Package
}

var _ Engine = (*scriptedEngine)(nil)

func (e *scriptedEngine) Name() string { return e.name }

// Resolve returns the one value the package reads for key. Its refusal names
// what the engine holds nothing under, and nothing falls back to another
// store.
func (e *scriptedEngine) Resolve(ctx context.Context, key string) (string, error) {
	input, err := json.Marshal(struct {
		Key string `json:"key"`
	}{key})
	if err != nil {
		return "", fmt.Errorf("secret engine %s: key %q: %w", e.name, key, err)
	}
	out, err := e.pkg.Run(ctx, pkghost.Call{
		Operation: pkghost.SecretOperation, Input: input, Digest: pkghost.Digest(pkghost.SecretOperation, input),
	})
	if err != nil {
		return "", fmt.Errorf("secret engine %s: %w", e.name, err)
	}
	return out.Value, nil
}

// serveEngine makes the package installation a runs answer the references that
// name it, until the installation is released.
func (m *Module) serveEngine(a store.Installed, c *scriptedClient) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.engines == nil {
		m.engines = map[string]Engine{}
	}
	m.engines[a.ID.String()] = &scriptedEngine{name: a.Name, pkg: c.pkg}
}

// engineFor returns the engine a reference made for scope s names: the one
// compiled into core, or the package a running secret engine installation of
// that name serves.
func (m *Module) engineFor(s Scope, name string) (Engine, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if e, ok := m.builtin[name]; ok {
		return e, true
	}
	mem, ok := m.idx.resolve(s, name)
	if !ok {
		return nil, false
	}
	e, ok := m.engines[mem.id]
	return e, ok
}

// engineSchemes names the engines a reference made for scope s may use, so a
// refused reference can say which schemes exist.
func (m *Module) engineSchemes(s Scope) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := slices.Collect(maps.Keys(m.builtin))
	for id, mem := range m.idx.members {
		if _, served := m.engines[id]; served && m.idx.usable(s, mem) {
			names = append(names, mem.name)
		}
	}
	slices.Sort(names)
	if len(names) == 0 {
		return "no secret engine"
	}
	return strings.Join(slices.Compact(names), ", ")
}
