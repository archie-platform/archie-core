package catalogue

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// TestOCIScriptPackage verifies that the signed pin binds both the manifest
// shown to the operator and the script fetched for installation.
func TestOCIScriptPackage(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const declaration = `{"name":"demo","version":"1.0.0","settings":[{"key":"url","label":"URL"}],"grants":{"hosts":["example.test"],"secrets":["api.token"]}}`
	layer := []byte(`{"manifest":` + declaration + `,"script":"function run() {}"}`)
	pkg := testManifest(t, layer, map[string]string{"dev.archie.script.v1": declaration})
	pin := digest.FromBytes(pkg)
	for _, tamper := range []bool{false, true} {
		t.Run(strconv.FormatBool(tamper), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				catalogue := fmt.Appendf(nil, `{"issued_at":"2026-11-23T00:00:00Z","packages":[{"name":"demo","surface":"connectors","version":"1.0.0","reference":"%s/connectors-demo","digest":"%s"}]}`, r.Host, pin)
				sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, catalogue))
				media := ocispec.MediaTypeImageManifest
				var data []byte
				switch r.URL.Path {
				case "/v2/catalogue/manifests/latest":
					data = testManifest(t, catalogue, map[string]string{catalogueSignature: sig})
				case "/v2/catalogue/blobs/" + digest.FromBytes(catalogue).String():
					media, data = "application/octet-stream", catalogue
				case "/v2/connectors-demo/manifests/" + pin.String():
					data = pkg
				case "/v2/connectors-demo/blobs/" + digest.FromBytes(layer).String():
					media, data = "application/octet-stream", layer
					if tamper {
						data = append(append([]byte(nil), layer...), ' ')
					}
				default:
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", media)
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				w.Header().Set("Docker-Content-Digest", digest.FromBytes(data).String())
				_, _ = w.Write(data)
			}))
			defer srv.Close()
			f := NewFetcher(t.TempDir())
			loc := strings.TrimPrefix(srv.URL, "http://") + "/catalogue"
			doc, err := f.Read(t.Context(), loc, pub)
			if err != nil {
				t.Fatal(err)
			}
			entry, ok := doc.Entry("demo")
			if !ok {
				t.Fatal("missing package")
			}
			v, ok := entry.Latest()
			if !ok || len(v.Manifest) == 0 || !v.Grants.Covers(Grants{Egress: []string{"example.test"}, Credentials: []string{"api.token"}}) || len(v.Settings) != 1 {
				t.Fatalf("missing signed declaration: %+v", v)
			}
			path, _, err := f.FetchVersion(t.Context(), "demo", loc, v)
			if tamper {
				if err == nil {
					t.Fatal("accepted modified script")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path) //nolint:gosec // path comes from a test fetcher
			if err != nil {
				t.Fatal(err)
			}
			var bundle struct {
				Manifest json.RawMessage `json:"manifest"`
				Script   string          `json:"script"`
			}
			if err = json.Unmarshal(got, &bundle); err != nil || string(bundle.Manifest) != declaration {
				t.Fatalf("bundle mismatch: %v", err)
			}
		})
	}
}
