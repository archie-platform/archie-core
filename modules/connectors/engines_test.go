package connectors

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors/packages/bws"
	"github.com/archie-platform/archie-core/modules/connectors/packages/vault"
)

// TestAgeEngineResolvesFromAnEncryptedFile guards the engine this instance's
// secret references resolve through: the file is read with the identity in a
// separate file, a value may hold "=", an empty value counts as missing, a key
// the file doesn't hold is not found rather than unavailable, and a
// passphrase-protected identity is refused instead of read as a key.
func TestAgeEngineResolvesFromAnEncryptedFile(t *testing.T) {
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file := writeSealed(t, dir, "secrets.age", identity.Recipient(), "# a comment\nAPI_TOKEN=s3cr3t\nPASSWORD=a=b\nEMPTY=\n")
	identityFile := writeFile(t, dir, "identity.txt", identity.String())

	e, err := newAgeEngine(file, identityFile, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		key     string
		want    string
		missing bool
	}{
		{name: "a plain value", key: "API_TOKEN", want: "s3cr3t"},
		{name: "a value holding an equals sign", key: "PASSWORD", want: "a=b"},
		{name: "an empty value", key: "EMPTY", missing: true},
		{name: "a key the file doesn't hold", key: "ABSENT", missing: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := e.Resolve(t.Context(), tt.key)
			if tt.missing {
				if !errors.Is(err, ErrSecretNotFound) {
					t.Fatalf("Resolve(%q) = (%q, %v), want ErrSecretNotFound", tt.key, got, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("Resolve(%q) = (%q, %v), want %q", tt.key, got, err, tt.want)
			}
		})
	}

	// A second identity cannot open the file, so the engine reports the
	// failure instead of an empty secret.
	other, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := newAgeEngine(file, writeFile(t, dir, "other.txt", other.String()), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.Resolve(t.Context(), "API_TOKEN"); err == nil {
		t.Fatal("Resolve with the wrong identity returned a value")
	}

	// A passphrase-protected identity has nobody to type the passphrase.
	passphrase := writeFile(t, dir, "passphrase.age", "age-encryption.org/v1\n-> scrypt\n")
	protected, err := newAgeEngine(file, passphrase, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := protected.Resolve(t.Context(), "API_TOKEN"); err == nil {
		t.Fatal("Resolve with a passphrase-protected identity returned a value")
	}
}

func writeSealed(t *testing.T, dir, name string, recipient age.Recipient, plain string) string {
	t.Helper()
	var sealed bytes.Buffer
	w, err := age.Encrypt(&sealed, recipient)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, sealed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// scriptedVersion is a package version's script, as the store keeps it.
type scriptedVersion []byte

func (s scriptedVersion) Script(context.Context, uuid.UUID) ([]byte, error) { return s, nil }
func (scriptedVersion) StateFor(uuid.UUID, string) *store.PackageState      { return nil }

// vaultStub answers the reads the Vault package makes: one secret with one
// field under a KV version 2 mount. It answers only a read that carries the
// installation's token, so a value that comes back proves the credential slot
// reached the package.
type vaultStub struct{ token string }

func (v vaultStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Vault-Token") != v.token {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if strings.TrimPrefix(r.URL.Path, "/v1/") != "secret/data/app/config" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"data":{"data":{"password":"s3cr3t"},"metadata":{"version":1}}}`)
}

// TestSecretEnginePackageAnswersReferences guards the two halves of a secret
// engine: the age engine compiled into core still resolves its own references,
// and a reference whose scheme names an installed secret engine package is
// answered by that package's read operation. The Vault package is installed the
// way any package is, a missing key is refused by the engine that was asked,
// and a scheme that names neither kind is refused with the schemes that exist.
func TestSecretEnginePackageAnswersReferences(t *testing.T) {
	const token = "fake-vault-token-never-a-real-one" //nolint:gosec // a fake token the stub compares against
	srv := httptest.NewServer(vaultStub{token: token})
	t.Cleanup(srv.Close)

	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := seal.New(identity.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	m := &Module{
		scripts: script.New(script.DefaultLimits), log: slog.New(slog.DiscardHandler), sealer: sealer,
		failed: map[string]string{}, running: map[string]*Connector{}, guards: map[string]*Guard{},
		servers: map[string]*Server{}, stops: map[string]context.CancelFunc{},
	}
	reg := &fakeRegistry{}
	m.store = reg
	if err := m.UseAgeEngine(
		writeSealed(t, dir, "secrets.age", identity.Recipient(), "API_TOKEN=from-age\n"),
		writeFile(t, dir, "identity.txt", identity.String()),
	); err != nil {
		t.Fatal(err)
	}

	pkg, ver, err := m.AcceptPackage(t.Context(), vault.Manifest(), vault.Script(), "tester")
	if err != nil {
		t.Fatalf("accept the Vault package: %v", err)
	}
	if pkg.Contract != store.ContractSecretEngine {
		t.Fatalf("contract = %q, want the package installed as a secret engine", pkg.Contract)
	}
	settings, err := json.Marshal(map[string]string{"base_url": srv.URL, "mount": "secret", "kv_version": "2"})
	if err != nil {
		t.Fatal(err)
	}
	slots, err := json.Marshal(map[string]string{"vault": "vault-token"})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(map[string]Field{"token": {Value: token}})
	if err != nil {
		t.Fatal(err)
	}
	owner := store.Owner{Scope: store.ScopeInstance}
	sealed, err := sealer.Seal(credentialLabel(owner, "vault-token", "bearer"), plain)
	if err != nil {
		t.Fatal(err)
	}
	reg.creds = []store.Credential{{Scope: store.ScopeInstance, Name: "vault-token", Kind: "bearer", Sealed: sealed}}

	a := withVersion(store.Installed{
		ID: uuid.New(), PackageID: pkg.ID, Scope: store.ScopeInstance, Name: "vault", PackageName: pkg.Name,
		Contract: pkg.Contract, Enabled: true, Egress: []string{"127.0.0.1"}, Settings: settings, Credentials: slots,
	}, ver, false)
	reg.installed = map[string]store.Installed{"vault": a}
	m.packages = scriptedVersion(ver.Script)
	if err := m.launch(t.Context(), a); err != nil {
		t.Fatalf("launch the Vault package: %v", err)
	}
	if _, err := m.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	resolve := func(engine, key string) (string, error) {
		t.Helper()
		return m.resolveField(t.Context(), store.ContractConnector, owner, Field{Engine: engine, Key: key})
	}
	got, err := resolve("vault", "app/config/password")
	if err != nil || got != "s3cr3t" {
		t.Fatalf("vault:app/config/password = (%q, %v), want the value the server holds", got, err)
	}
	for _, tt := range []struct{ key, wantErr string }{
		{key: "app/config/absent", wantErr: "vault holds no absent under secret/app/config"},
		{key: "app/missing/password", wantErr: "vault holds no secret at secret/app/missing"},
	} {
		if got, err := resolve("vault", tt.key); err == nil || !strings.Contains(err.Error(), tt.wantErr) || got != "" {
			t.Errorf("resolve(%q) = (%q, %v), want it refused naming %q", tt.key, got, err, tt.wantErr)
		}
	}
	if got, err := resolve("age", "API_TOKEN"); err != nil || got != "from-age" {
		t.Fatalf("age:API_TOKEN = (%q, %v), want the compiled engine still to resolve", got, err)
	}
	if _, err := resolve("bws", "any"); err == nil || !strings.Contains(err.Error(), "age") || !strings.Contains(err.Error(), "vault") {
		t.Fatalf("a reference naming no installed engine gave %v, want the schemes that exist", err)
	}
}

func encryptBWSEncString(t *testing.T, key, plain []byte) string {
	t.Helper()
	iv := bytes.Repeat([]byte{0x33}, aes.BlockSize)
	block, err := aes.NewCipher(key[:32])
	if err != nil {
		t.Fatal(err)
	}
	padLen := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(padLen)}, padLen)...)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
	m := hmac.New(sha256.New, key[32:64])
	m.Write(iv)
	m.Write(ct)
	return "2." + base64.StdEncoding.EncodeToString(iv) + "|" +
		base64.StdEncoding.EncodeToString(ct) + "|" +
		base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// TestBitwardenSecretEngineResolvesReferences guards #200 end to end through
// connectors.Module: accepting and launching the bws package resolves
// bws:<key> references from a fake Bitwarden Secrets Manager API.
func TestBitwardenSecretEngineResolvesReferences(t *testing.T) {
	const (
		orgID = "11111111-2222-3333-4444-555555555555"
		//nolint:gosec // plainly fake Bitwarden access token for unit testing
		accessToken = "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.fake-bws-secret:X8vbvA0bduihIDe/qrzIQQ=="
		//nolint:gosec // plainly fake Bitwarden session token for unit testing
		sessionToken = "fake-session-jwt"
	)
	seed, err := base64.StdEncoding.DecodeString("X8vbvA0bduihIDe/qrzIQQ==")
	if err != nil {
		t.Fatal(err)
	}
	tokenKey, err := hkdf.Key(sha256.New, seed, []byte("bitwarden-accesstoken"), "sm-access-token", 64)
	if err != nil {
		t.Fatal(err)
	}
	orgKey := bytes.Repeat([]byte{0x5a}, 64)
	envJSON, _ := json.Marshal(map[string]string{"encryptionKey": base64.StdEncoding.EncodeToString(orgKey)})
	envEnc := encryptBWSEncString(t, tokenKey, envJSON)
	keyEnc := encryptBWSEncString(t, orgKey, []byte("API_SECRET"))
	valEnc := encryptBWSEncString(t, orgKey, []byte("decrypted-bws-value"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/identity/connect/token":
			_, _ = io.WriteString(w, `{"access_token":"`+sessionToken+`","expires_in":3600,"token_type":"Bearer","scope":"api.secrets","encrypted_payload":"`+envEnc+`"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/organizations/"+orgID+"/secrets":
			if r.Header.Get("Authorization") != "Bearer "+sessionToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"secrets":[{"id":"sec-1","organizationId":"`+orgID+`","key":"`+keyEnc+`"}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/secrets/sec-1":
			if r.Header.Get("Authorization") != "Bearer "+sessionToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"id":"sec-1","organizationId":"`+orgID+`","key":"`+keyEnc+`","value":"`+valEnc+`"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := seal.New(identity.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{
		scripts: script.New(script.DefaultLimits), log: slog.New(slog.DiscardHandler), sealer: sealer,
		failed: map[string]string{}, running: map[string]*Connector{}, guards: map[string]*Guard{},
		servers: map[string]*Server{}, stops: map[string]context.CancelFunc{},
	}
	reg := &fakeRegistry{}
	m.store = reg
	pkg, ver, err := m.AcceptPackage(t.Context(), bws.Manifest(), bws.Script(), "tester")
	if err != nil {
		t.Fatalf("accept bws package: %v", err)
	}
	if pkg.Contract != store.ContractSecretEngine {
		t.Fatalf("contract = %q, want secret_engine", pkg.Contract)
	}
	settings, _ := json.Marshal(map[string]string{"base_url": srv.URL, "organization_id": orgID})
	slots, _ := json.Marshal(map[string]string{"bws": "bws-cred"})
	plain, _ := json.Marshal(map[string]Field{"access_token": {Value: accessToken}})
	owner := store.Owner{Scope: store.ScopeInstance}
	sealed, err := sealer.Seal(credentialLabel(owner, "bws-cred", "bearer"), plain)
	if err != nil {
		t.Fatal(err)
	}
	reg.creds = []store.Credential{{Scope: store.ScopeInstance, Name: "bws-cred", Kind: "bearer", Sealed: sealed}}

	a := withVersion(store.Installed{
		ID: uuid.New(), PackageID: pkg.ID, Scope: store.ScopeInstance, Name: "bws", PackageName: pkg.Name,
		Contract: pkg.Contract, Enabled: true, Egress: []string{"127.0.0.1"}, Settings: settings, Credentials: slots,
	}, ver, false)
	reg.installed = map[string]store.Installed{"bws": a}
	m.packages = scriptedVersion(ver.Script)
	if err := m.launch(t.Context(), a); err != nil {
		t.Fatalf("launch bws: %v", err)
	}
	if _, err := m.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	got, err := m.resolveField(t.Context(), store.ContractConnector, owner, Field{Engine: "bws", Key: "API_SECRET"})
	if err != nil || got != "decrypted-bws-value" {
		t.Fatalf("bws:API_SECRET = (%q, %v), want decrypted-bws-value", got, err)
	}
	if got, err := m.resolveField(t.Context(), store.ContractConnector, owner, Field{Engine: "bws", Key: "MISSING"}); err == nil || !strings.Contains(err.Error(), "MISSING") || got != "" {
		t.Fatalf("bws:MISSING = (%q, %v), want error naming MISSING", got, err)
	}
}
