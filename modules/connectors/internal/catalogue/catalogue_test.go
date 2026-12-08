package catalogue

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFetchRefusesAnArtifactWhoseDigestDoesNotMatch guards the install
// boundary: a catalogue pins a digest, and bytes that don't hash to it are
// never kept.
func TestFetchRefusesAnArtifactWhoseDigestDoesNotMatch(t *testing.T) {
	body := []byte("an extension binary")
	sum := sha256.Sum256(body)
	good := hex.EncodeToString(sum[:])
	bad := "0000000000000000000000000000000000000000000000000000000000000000"

	cases := []struct {
		name    string
		digest  string
		wantErr error
	}{
		{"a matching digest is kept", "sha256:" + good, nil},
		{"a different digest is refused", bad, ErrDigestMismatch},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			artifact := filepath.Join(dir, "artifact")
			if err := os.WriteFile(artifact, body, 0o600); err != nil {
				t.Fatal(err)
			}
			f := NewFetcher(filepath.Join(dir, "kept"))
			got, err := f.Fetch(context.Background(), "example", artifact, c.digest)
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("Fetch() error = %v, want %v", err, c.wantErr)
			}
			if c.wantErr != nil {
				if got != "" {
					t.Fatalf("Fetch() kept %q for a mismatched artifact", got)
				}
				return
			}
			raw, err := os.ReadFile(got) //nolint:gosec // the path is the fetcher's own output under t.TempDir
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != string(body) {
				t.Fatalf("Fetch() kept %q, want %q", raw, body)
			}
		})
	}
}

// TestAcceptRefusesGrantsTheExtensionNeverDeclared guards the grant boundary:
// an operator may narrow what a version declared, never widen it.
func TestAcceptRefusesGrantsTheExtensionNeverDeclared(t *testing.T) {
	declared := Grants{Egress: []string{"api.example.com"}, Env: []string{"HOME"}, Credentials: []string{"token"}}

	cases := []struct {
		name    string
		grants  Grants
		wantErr error
	}{
		{"declared grants are accepted", declared, nil},
		{"fewer than declared are accepted", Grants{Egress: []string{"api.example.com"}}, nil},
		{"an undeclared host is refused", Grants{Egress: []string{"elsewhere.example.com"}}, ErrBeyondDeclared},
		{"an undeclared credential is refused", Grants{Credentials: []string{"other"}}, ErrBeyondDeclared},
		{"no egress narrows a host grant", Grants{}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Accept(declared, c.grants); !errors.Is(err, c.wantErr) {
				t.Fatalf("Accept() error = %v, want %v", err, c.wantErr)
			}
		})
	}
}

// TestCatalogueNormalisesRootSecretKeysAndRejectsNestedSecrets guards the
// catalogue schema boundary against secret references below the root.
func TestCatalogueNormalisesRootSecretKeysAndRejectsNestedSecrets(t *testing.T) {
	entry := Entry{
		Name: "example", Contract: "connector",
		Versions: []Version{{Version: "1.0.0", Artifact: "example", Digest: strings.Repeat("a", 64), Settings: []Setting{
			{Key: "hosts", Label: "Hosts", Type: "list", Items: &SettingItem{Type: "object", Fields: []Setting{{Key: "address", Label: "Address", Required: true}}}},
			{Key: "token", Label: "Token", Secret: true},
		}}},
	}
	normalised, err := entry.Normalised()
	if err != nil {
		t.Fatalf("Normalised() error = %v", err)
	}
	settings := normalised.Versions[0].Settings
	if settings[1].Key != "token_ref" {
		t.Fatalf("secret key = %q, want token_ref", settings[1].Key)
	}
	settings[0].Items.Fields[0].Secret = true
	entry.Versions[0].Settings = settings
	if _, err := entry.Normalised(); err == nil || !strings.Contains(err.Error(), "only at the root setting level") {
		t.Fatalf("nested secret error = %v, want root-only validation", err)
	}
}

func TestCatalogueRejectsInvalidSecretReferenceNames(t *testing.T) {
	cases := []struct {
		name     string
		settings []Setting
	}{
		{
			name:     "ordinary key ends in ref",
			settings: []Setting{{Key: "token_ref", Label: "Token"}},
		},
		{
			name:     "secret key already ends in ref",
			settings: []Setting{{Key: "token_ref", Label: "Token", Secret: true}},
		},
		{
			name: "secret and ordinary keys expose same ref",
			settings: []Setting{
				{Key: "token", Label: "Token", Secret: true},
				{Key: "token_ref", Label: "Token reference"},
			},
		},
		{
			name: "duplicate secrets expose same ref",
			settings: []Setting{
				{Key: "token", Label: "Token one", Secret: true},
				{Key: "token", Label: "Token two", Secret: true},
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			entry := Entry{
				Name: "example", Contract: "connector",
				Versions: []Version{{
					Version: "1.0.0", Artifact: "example", Digest: strings.Repeat("a", 64), Settings: tt.settings,
				}},
			}
			if _, err := entry.Normalised(); err == nil {
				t.Fatal("Normalised() accepted invalid secret reference setting names")
			}
		})
	}
}

// TestVerifyRefusesAForgedOrMalformedCatalogue guards the trust boundary: the
// catalogue is read only when the configured key signs it, and an unsigned
// ordering or a duplicate entry is refused even then.
func TestVerifyRefusesAForgedOrMalformedCatalogue(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	digest := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	entry := `{"name":"example","contract":"connector","versions":[{"version":"1.0.0","artifact":"example","digest":"` + digest + `"}]}`
	twice := `{"name":"twice","contract":"connector","versions":[{"version":"1.0.0","artifact":"a","digest":"` + digest + `"},{"version":"1.0.0","artifact":"b","digest":"` + digest + `"}]}`
	signed := func(body string) []byte {
		return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(body))))
	}
	good := `{"issued_at":"2026-11-22T00:00:00Z","extensions":[` + entry + `]}`
	unsigned := `{"extensions":[` + entry + `]}`
	duplicate := `{"issued_at":"2026-11-22T00:00:00Z","extensions":[` + entry + `,` + entry + `]}`
	versionTwice := `{"issued_at":"2026-11-22T00:00:00Z","extensions":[` + twice + `]}`
	_, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		body string
		sig  []byte
		ok   bool
	}{
		{"a signed catalogue is read", good, signed(good), true},
		{"bytes changed after signing are refused", good + " ", signed(good), false},
		{"another key's signature is refused", good, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(other, []byte(good)))), false},
		{"a catalogue with no issue time is refused", unsigned, signed(unsigned), false},
		{"an entry listed twice is refused", duplicate, signed(duplicate), false},
		{"a version listed twice is refused", versionTwice, signed(versionTwice), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Verify([]byte(c.body), c.sig, pub)
			if c.ok && err != nil {
				t.Fatalf("Verify() error = %v, want none", err)
			}
			if !c.ok && err == nil {
				t.Fatal("Verify() accepted a catalogue it must refuse")
			}
		})
	}
}

// TestWildcardHostGrantsCanBeNarrowed ensures accepting a concrete host doesn't
// permit widening it again during an automatic update.
func TestWildcardHostGrantsCanBeNarrowed(t *testing.T) {
	for _, tc := range []struct {
		declared, accepted string
		allowed            bool
	}{
		{"*", "api.github.com", true},
		{"*.example.com", "api.example.com", true},
		{"*.example.com", "example.com", false},
		{"api.example.com", "*", false},
		{"api.example.com", "other.example.com", false},
	} {
		t.Run(tc.declared+"_"+tc.accepted, func(t *testing.T) {
			_, err := Accept(Grants{Egress: []string{tc.declared}}, Grants{Egress: []string{tc.accepted}})
			if (err == nil) != tc.allowed {
				t.Fatalf("Accept error = %v, want allowed %t", err, tc.allowed)
			}
		})
	}
}
