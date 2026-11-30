package vault_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/packages/vault"
)

const (
	mountV2 = "secret"
	mountV1 = "kv"
	// token is a plainly fake Vault token. The fake server answers only a
	// request that carries it in the header Vault reads, so a read that
	// succeeds proves the package put it there.
	token = "fake-vault-token-never-a-real-one" //nolint:gosec // a fake token the fake server compares against
)

// read is one request the fake server answered.
type read struct {
	path  string
	query string
	token string
}

// fakeVault is a Vault stand-in: a KV version 2 mount holding one secret with
// two versions, one secret whose version was deleted, and a path the policy
// refuses, plus a KV version 1 mount holding the same secret unversioned.
type fakeVault struct {
	mu    sync.Mutex
	reads []read
}

func (f *fakeVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reads = append(f.reads, read{path: r.URL.Path, query: r.URL.RawQuery, token: r.Header.Get("X-Vault-Token")})
	f.mu.Unlock()
	if r.Header.Get("X-Vault-Token") != token {
		write(w, http.StatusForbidden, `{"errors":["permission denied"]}`)
		return
	}
	switch strings.TrimPrefix(r.URL.Path, "/v1/") {
	case mountV2 + "/data/app/config":
		switch r.URL.Query().Get("version") {
		case "":
			write(w, http.StatusOK, `{"data":{"data":{"password":"s3cr3t","port":5432,"empty":""},"metadata":{"version":2}}}`)
		case "1":
			write(w, http.StatusOK, `{"data":{"data":{"password":"older-s3cr3t"},"metadata":{"version":1}}}`)
		default:
			write(w, http.StatusNotFound, `{"errors":[]}`)
		}
	case mountV2 + "/data/app/gone":
		write(w, http.StatusOK, `{"data":{"data":null,"metadata":{"deletion_time":"2026-01-01T00:00:00Z"}}}`)
	case mountV2 + "/data/denied/config":
		write(w, http.StatusForbidden, `{"errors":["permission denied"]}`)
	case mountV1 + "/app/config":
		write(w, http.StatusOK, `{"data":{"password":"plain-s3cr3t"}}`)
	default:
		write(w, http.StatusNotFound, `{"errors":[]}`)
	}
}

// last returns the request the fake answered last.
func (f *fakeVault) last(t *testing.T) read {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reads) == 0 {
		t.Fatal("the package made no request")
	}
	return f.reads[len(f.reads)-1]
}

func write(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// testFetcher performs the request the package built, the way pkghost.HTTPFetcher
// does in the binary.
type testFetcher struct{}

func (testFetcher) Do(ctx context.Context, r pkghost.FetchRequest) (pkghost.FetchResponse, error) {
	req, err := http.NewRequestWithContext(ctx, r.Method, r.URL.String(), bytes.NewReader(r.Body))
	if err != nil {
		return pkghost.FetchResponse{}, err
	}
	for k, v := range r.Header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // the URL is the test server's
	if err != nil {
		return pkghost.FetchResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(r.MaxResponse)))
	if err != nil {
		return pkghost.FetchResponse{}, err
	}
	return pkghost.FetchResponse{Status: resp.StatusCode, Body: body}, nil
}

// secret is the credential slot's value: the token an operator stored.
type secret string

func (s secret) Secret(context.Context, string) ([]byte, error) { return []byte(s), nil }

// load accepts the package the way the package API does, with the settings and
// the accepted host an installation of it carries.
func load(t *testing.T, srv *httptest.Server, mount, kvVersion string) *pkghost.Package {
	t.Helper()
	man, err := pkghost.ParseManifest(vault.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), man.Name, string(vault.Script()))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := pkghost.New(man, rt)
	if err != nil {
		t.Fatal(err)
	}
	hf := pkghost.NewHostFunctions(man, pkghost.Backends{Fetch: testFetcher{}, Secrets: secret(token)}, pkghost.DefaultHostLimits)
	hf.UseSettings(map[string]string{"base_url": srv.URL, "mount": mount, "kv_version": kvVersion})
	if err := hf.AcceptHosts([]string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if err := hf.Bind(rt); err != nil {
		t.Fatal(err)
	}
	return pkg
}

func readKey(t *testing.T, p *pkghost.Package, input string) (pkghost.Output, error) {
	t.Helper()
	in := jsontext.Value(input)
	return p.Run(t.Context(), pkghost.Call{Operation: "read", Input: in, Digest: pkghost.Digest("read", in)})
}

// TestReadResolvesTheFieldTheReferenceNames guards the resolution the old engine
// kept: the mount and its KV version come from settings, a KV version 2 read
// goes through data/ and takes the value from under data.data, a version can be
// asked for, and the token rides in the header Vault reads.
func TestReadResolvesTheFieldTheReferenceNames(t *testing.T) {
	tests := []struct {
		name, mount, kvVersion string
		input, want, wantPath  string
		wantQuery              string
	}{
		{
			name: "kv version 2", mount: mountV2, kvVersion: "2",
			input: `{"key":"app/config/password"}`, want: "s3cr3t", wantPath: "/v1/secret/data/app/config",
		},
		{
			name: "kv version 2 by version", mount: mountV2, kvVersion: "2",
			input: `{"key":"app/config/password","version":1}`, want: "older-s3cr3t",
			wantPath: "/v1/secret/data/app/config", wantQuery: "version=1",
		},
		{
			name: "kv version 1", mount: mountV1, kvVersion: "1",
			input: `{"key":"app/config/password"}`, want: "plain-s3cr3t", wantPath: "/v1/kv/app/config",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeVault{}
			srv := httptest.NewServer(f)
			t.Cleanup(srv.Close)
			p := load(t, srv, tt.mount, tt.kvVersion)
			out, err := readKey(t, p, tt.input)
			if err != nil {
				t.Fatal(err)
			}
			if out.Value != tt.want || !out.Secret {
				t.Fatalf("output = %+v, want the secret value %q", out, tt.want)
			}
			got := f.last(t)
			if got.path != tt.wantPath || got.query != tt.wantQuery {
				t.Errorf("read %s?%s, want %s?%s", got.path, got.query, tt.wantPath, tt.wantQuery)
			}
			if got.token != token {
				t.Errorf("X-Vault-Token = %q, want the installation's token", got.token)
			}
		})
	}
}

// TestReadNamesWhatIsMissing guards the refusal the old engine kept: a secret the
// mount doesn't hold, a field it lacks, a value that isn't a string, a version
// deleted on a KV version 2 mount and a read the policy refuses are each an
// error naming what was missing, never an empty value and never a fallback to
// another store.
func TestReadNamesWhatIsMissing(t *testing.T) {
	tests := []struct {
		name, mount, kvVersion, input, wantErr string
	}{
		{
			name: "no such secret", mount: mountV2, kvVersion: "2",
			input: `{"key":"app/missing/password"}`, wantErr: "holds no secret at secret/app/missing",
		},
		{
			name: "no such field", mount: mountV2, kvVersion: "2",
			input: `{"key":"app/config/absent"}`, wantErr: "holds no absent under secret/app/config",
		},
		{
			name: "an empty field", mount: mountV2, kvVersion: "2",
			input: `{"key":"app/config/empty"}`, wantErr: "holds no empty under secret/app/config",
		},
		{
			name: "a field that isn't a string", mount: mountV2, kvVersion: "2",
			input: `{"key":"app/config/port"}`, wantErr: "port under secret/app/config isn't a string",
		},
		{
			name: "a version deleted", mount: mountV2, kvVersion: "2",
			input: `{"key":"app/gone/password"}`, wantErr: "holds no secret at secret/app/gone",
		},
		{
			name: "a read the policy refuses", mount: mountV2, kvVersion: "2",
			input: `{"key":"denied/config/password"}`, wantErr: "vault answered 403 for secret/denied/config",
		},
		{
			name: "a version on a kv version 1 mount", mount: mountV1, kvVersion: "1",
			input: `{"key":"app/config/password","version":2}`, wantErr: "KV version 1, which keeps no secret versions",
		},
		{
			name: "a reference without a field", mount: mountV2, kvVersion: "2",
			input: `{"key":"password"}`, wantErr: "needs a path inside the mount and a field",
		},
		{
			name: "a path that climbs out", mount: mountV2, kvVersion: "2",
			input: `{"key":"app/../config/password"}`, wantErr: "doesn't name a secret path",
		},
		{
			name: "a field that isn't a name", mount: mountV2, kvVersion: "2",
			input: `{"key":"app/config/pass word"}`, wantErr: "doesn't name a field",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeVault{}
			srv := httptest.NewServer(f)
			t.Cleanup(srv.Close)
			p := load(t, srv, tt.mount, tt.kvVersion)
			out, err := readKey(t, p, tt.input)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to say %q", err, tt.wantErr)
			}
			if out.Value != "" {
				t.Errorf("a refused read returned %q, want no value", out.Value)
			}
		})
	}
}
