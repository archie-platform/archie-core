package connectors

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"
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
