package catalogue

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote/auth"
)

func TestRegistryAuthCredentialFunc(t *testing.T) {
	dir := t.TempDir()
	authJSON := filepath.Join(dir, "config.json")
	encoded := base64.StdEncoding.EncodeToString([]byte("robot:secret-pass"))
	if err := os.WriteFile(authJSON, []byte(`{
		"auths": {
			"https://registry.internal:5000/v2/": {"auth": "`+encoded+`"},
			"ghcr.io": {"username": "gh-user", "password": "gh-token"},
			"https://index.docker.io/v1/": {"username": "hub-user", "password": "hub-pass"}
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	badJSON := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSON, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("empty config returns nil", func(t *testing.T) {
		fn, err := (RegistryAuth{}).CredentialFunc()
		if err != nil || fn != nil {
			t.Fatalf("got (%v, %v), want (nil, nil)", fn != nil, err)
		}
	})

	t.Run("partial static credentials fail closed", func(t *testing.T) {
		if _, err := (RegistryAuth{Username: "alice"}).CredentialFunc(); err == nil {
			t.Fatal("expected error for username without password")
		}
		if _, err := (RegistryAuth{Password: "secret"}).CredentialFunc(); err == nil {
			t.Fatal("expected error for password without username")
		}
	})

	t.Run("bad auth file fails closed", func(t *testing.T) {
		if _, err := (RegistryAuth{AuthFile: badJSON}).CredentialFunc(); err == nil {
			t.Fatal("expected error for invalid JSON auth file")
		}
		if _, err := (RegistryAuth{AuthFile: filepath.Join(dir, "missing.json")}).CredentialFunc(); err == nil {
			t.Fatal("expected error for missing auth file")
		}
	})

	t.Run("static credentials override auth file", func(t *testing.T) {
		fn, err := (RegistryAuth{Username: "static", Password: "pw", AuthFile: authJSON}).CredentialFunc()
		if err != nil {
			t.Fatal(err)
		}
		got, err := fn(t.Context(), "ghcr.io")
		if err != nil || got.Username != "static" || got.Password != "pw" {
			t.Fatalf("got (%+v, %v), want static/pw", got, err)
		}
	})

	t.Run("docker config lookup normalises schemes and aliases", func(t *testing.T) {
		fn, err := (RegistryAuth{AuthFile: authJSON}).CredentialFunc()
		if err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			host     string
			wantUser string
			wantPass string
		}{
			{"registry.internal:5000", "robot", "secret-pass"},
			{"ghcr.io", "gh-user", "gh-token"},
			{"registry-1.docker.io", "hub-user", "hub-pass"},
			{"unknown.example", "", ""},
		}
		for _, tc := range cases {
			got, err := fn(t.Context(), tc.host)
			if err != nil {
				t.Fatalf("%s: %v", tc.host, err)
			}
			if got.Username != tc.wantUser || got.Password != tc.wantPass {
				t.Fatalf("%s: got (%q, %q), want (%q, %q)", tc.host, got.Username, got.Password, tc.wantUser, tc.wantPass)
			}
		}
		if cred, _ := fn(t.Context(), "unknown.example"); cred != auth.EmptyCredential {
			t.Fatalf("unmatched host returned %+v, want EmptyCredential", cred)
		}
	})
}

func TestReadOCISendsRegistryAuth(t *testing.T) {
	key, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const metadata = `apiVersion: dev.archie.package.v1
version: 1.0.0
contributes:
  extensions:
    - surface: guard
      path: bin/hours
files:
  - path: bin/hours
    mode: 493`
	pkg := testManifest(t, []byte("example"), map[string]string{packageDescriptor: metadata})
	pin := digest.FromBytes(pkg)
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("oci-user:oci-pass"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body := fmt.Appendf(nil, `{"issued_at":"2026-11-23T00:00:00Z","packages":[{"name":"hours","surface":"guards","version":"1.0.0","reference":"%s/guards-hours","digest":"%s"}]}`, r.Host, pin)
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(signer, body))
		media := ocispec.MediaTypeImageManifest
		var result []byte
		switch r.URL.Path {
		case "/v2/catalogue/manifests/latest":
			result = testManifest(t, body, map[string]string{catalogueSignature: sig})
		case "/v2/catalogue/blobs/" + digest.FromBytes(body).String():
			media, result = "application/octet-stream", body
		case "/v2/guards-hours/manifests/" + pin.String():
			result = pkg
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", media)
		w.Header().Set("Content-Length", strconv.Itoa(len(result)))
		w.Header().Set("Docker-Content-Digest", digest.FromBytes(result).String())
		_, _ = w.Write(result)
	}))
	t.Cleanup(srv.Close)

	credFn, err := (RegistryAuth{Username: "oci-user", Password: "oci-pass"}).CredentialFunc()
	if err != nil {
		t.Fatal(err)
	}
	f := NewFetcher(t.TempDir())
	f.Auth = credFn
	doc, err := f.Read(t.Context(), strings.TrimPrefix(srv.URL, "http://")+"/catalogue", key)
	if err != nil {
		t.Fatalf("Read protected OCI catalogue: %v", err)
	}
	if _, ok := doc.Entry("hours"); !ok {
		t.Fatal("missing hours entry from protected OCI catalogue")
	}
}
