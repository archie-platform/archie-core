package catalogue

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// TestReadOCIChecksSignatureAndPackagePin checks that a registry can't replace
// the package manifest that declares settings and grants.
func TestReadOCIChecksSignatureAndPackagePin(t *testing.T) {
	key, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const metadata = `apiVersion: dev.archie.package.v1
version: 1.0.0
settings:
  - key: timezone
    label: Time zone
  - key: judge_api_key
    label: Judge API key
    secret: true
grants:
  egress: [example.test:443]
contributes:
  extensions:
    - surface: guard
      path: bin/hours
files:
  - path: bin/hours
    mode: 493`
	pkg := testManifest(t, []byte("example"), map[string]string{packageDescriptor: metadata})
	pin := digest.FromBytes(pkg)
	for _, tc := range []struct {
		name, signature string
		tampered        bool
	}{
		{name: "verified metadata"},
		{name: "unsigned catalogue", signature: "invalid"},
		{name: "changed package", tampered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := fmt.Appendf(nil, `{"issued_at":"2026-11-23T00:00:00Z","packages":[{"name":"hours","surface":"guards","version":"1.0.0","reference":"%s/guards-hours","digest":"%s"}]}`, r.Host, pin)
				sig := tc.signature
				if sig == "" {
					sig = base64.StdEncoding.EncodeToString(ed25519.Sign(signer, body))
				}
				media := ocispec.MediaTypeImageManifest
				var result []byte
				switch r.URL.Path {
				case "/v2/catalogue/manifests/latest":
					result = testManifest(t, body, map[string]string{catalogueSignature: sig})
				case "/v2/catalogue/blobs/" + digest.FromBytes(body).String():
					media, result = "application/octet-stream", body
				case "/v2/guards-hours/manifests/" + pin.String():
					result = pkg
					if tc.tampered {
						result = append(append([]byte(nil), pkg...), ' ')
					}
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
			f := NewFetcher(t.TempDir())
			doc, err := f.Read(t.Context(), strings.TrimPrefix(srv.URL, "http://")+"/catalogue", key)
			switch {
			case tc.tampered:
				if err == nil {
					t.Fatal("accepted a different package from the digest requested")
				}
			case tc.signature != "":
				if !errors.Is(err, ErrBadSignature) {
					t.Fatalf("invalid catalogue signature: got %v, want ErrBadSignature", err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				entry, ok := doc.Entry("hours")
				v, offered := entry.Latest()
				if !ok || !offered || len(v.Settings) != 2 || v.Settings[0].Key != "timezone" || v.Settings[1].Key != "judge_api_key_ref" || !v.Grants.Covers(Grants{Egress: []string{"example.test:443"}}) {
					t.Fatalf("missing declared settings or grants: %+v", v)
				}
			}
		})
	}
}

func testManifest(t *testing.T, layer []byte, annotations map[string]string) []byte {
	t.Helper()
	data, err := json.Marshal(ocispec.Manifest{
		SchemaVersion: 2, MediaType: ocispec.MediaTypeImageManifest,
		Layers:      []ocispec.Descriptor{{Digest: digest.FromBytes(layer), Size: int64(len(layer))}},
		Annotations: annotations,
	})
	if err != nil {
		t.Error(err)
	}
	return data
}
