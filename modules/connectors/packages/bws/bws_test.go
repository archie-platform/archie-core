package bws_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/packages/bws"
)

const (
	orgID = "11111111-2222-3333-4444-555555555555"
	//nolint:gosec // plainly fake Bitwarden access token for unit testing
	accessToken = "0.ec2c1d46-6a4b-4751-a310-af9601317f2d.fake-bws-client-secret:X8vbvA0bduihIDe/qrzIQQ=="
	//nolint:gosec // plainly fake Bitwarden session token for unit testing
	sessionToken = "fake-bws-session-jwt-never-logged"
	clientID     = "ec2c1d46-6a4b-4751-a310-af9601317f2d"
	//nolint:gosec // plainly fake client secret matching accessToken above
	clientSecret = "fake-bws-client-secret"
)

func encryptEncString(t *testing.T, key, plain []byte) string {
	t.Helper()
	iv := bytes.Repeat([]byte{0x2a}, aes.BlockSize)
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

func tamperMAC(t *testing.T, enc string) string {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(enc, "2."), "|")
	mac, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	mac[0] ^= 0xff
	return "2." + parts[0] + "|" + parts[1] + "|" + base64.StdEncoding.EncodeToString(mac)
}

type fakeBWS struct {
	mu               sync.Mutex
	orgKey           []byte
	encryptedPayload string
	secrets          map[string]struct{ id, keyEnc, valEnc string }
	failStatus       int
	identityURL      string
	identityForm     string
	apiAuthHeaders   []string
	t                *testing.T
}

func newFakeBWS(t *testing.T) *fakeBWS {
	t.Helper()
	seed, err := base64.StdEncoding.DecodeString("X8vbvA0bduihIDe/qrzIQQ==")
	if err != nil {
		t.Fatal(err)
	}
	tokenKey, err := hkdf.Key(sha256.New, seed, []byte("bitwarden-accesstoken"), "sm-access-token", 64)
	if err != nil {
		t.Fatal(err)
	}
	orgKey := make([]byte, 64)
	for i := range orgKey {
		orgKey[i] = byte(i + 7)
	}
	envJSON, err := json.Marshal(map[string]string{"encryptionKey": base64.StdEncoding.EncodeToString(orgKey)})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeBWS{
		t:                t,
		orgKey:           orgKey,
		encryptedPayload: encryptEncString(t, tokenKey, envJSON),
		secrets:          map[string]struct{ id, keyEnc, valEnc string }{},
	}
	f.addSecret("aaaaaaa1-0000-0000-0000-000000000001", "DB_PASSWORD", "super-secret-db-pass")
	f.addSecret("aaaaaaa2-0000-0000-0000-000000000002", "OTHER_KEY", "other-secret-value")
	return f
}

func (f *fakeBWS) addSecret(id, key, val string) {
	f.secrets[id] = struct{ id, keyEnc, valEnc string }{
		id:     id,
		keyEnc: encryptEncString(f.t, f.orgKey, []byte(key)),
		valEnc: encryptEncString(f.t, f.orgKey, []byte(val)),
	}
}

func (f *fakeBWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStatus != 0 {
		w.WriteHeader(f.failStatus)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/identity/connect/token":
		f.identityURL = r.URL.String()
		raw, _ := io.ReadAll(r.Body)
		f.identityForm = string(raw)
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !strings.Contains(f.identityForm, "grant_type=client_credentials") ||
			!strings.Contains(f.identityForm, "client_id="+clientID) ||
			!strings.Contains(f.identityForm, "client_secret="+clientSecret) ||
			!strings.Contains(f.identityForm, "scope=api.secrets") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		out, _ := json.Marshal(map[string]any{
			"access_token":      sessionToken,
			"expires_in":        3600,
			"token_type":        "Bearer",
			"scope":             "api.secrets",
			"encrypted_payload": f.encryptedPayload,
		})
		_, _ = w.Write(out)
	case r.Method == http.MethodGet && r.URL.Path == "/api/organizations/"+orgID+"/secrets":
		f.apiAuthHeaders = append(f.apiAuthHeaders, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer "+sessionToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		rows := make([]map[string]any, 0, len(f.secrets))
		for _, s := range f.secrets {
			rows = append(rows, map[string]any{"id": s.id, "organizationId": orgID, "key": s.keyEnc})
		}
		out, _ := json.Marshal(map[string]any{"secrets": rows})
		_, _ = w.Write(out)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/secrets/"):
		f.apiAuthHeaders = append(f.apiAuthHeaders, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer "+sessionToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/secrets/")
		s, ok := f.secrets[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		out, _ := json.Marshal(map[string]any{
			"id": s.id, "organizationId": orgID, "key": s.keyEnc, "value": s.valEnc,
		})
		_, _ = w.Write(out)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type testFetcher struct{}

func (testFetcher) Do(ctx context.Context, r pkghost.FetchRequest) (pkghost.FetchResponse, error) {
	req, err := http.NewRequestWithContext(ctx, r.Method, r.URL.String(), bytes.NewReader(r.Body))
	if err != nil {
		return pkghost.FetchResponse{}, err
	}
	for k, v := range r.Header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test server URL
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

type secretVal string

func (s secretVal) Secret(context.Context, string) ([]byte, error) { return []byte(s), nil }

type recorder struct {
	mu      sync.Mutex
	records []pkghost.Record
}

func (r *recorder) Record(_ context.Context, rec pkghost.Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, rec)
}

func loadBWS(t *testing.T, baseURL string) (*pkghost.Package, *recorder) {
	t.Helper()
	man, err := pkghost.ParseManifest(bws.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), man.Name, string(bws.Script()))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := pkghost.New(man, rt)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	hf := pkghost.NewHostFunctions(man, pkghost.Backends{
		Fetch: testFetcher{}, Secrets: secretVal(accessToken), Record: rec,
	}, pkghost.DefaultHostLimits)
	hf.UseSettings(map[string]string{"base_url": baseURL, "organization_id": orgID})
	if err := hf.AcceptHosts([]string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if err := hf.Bind(rt); err != nil {
		t.Fatal(err)
	}
	return pkg, rec
}

func readKey(t *testing.T, pkg *pkghost.Package, key string) (pkghost.Output, error) {
	t.Helper()
	in, err := json.Marshal(map[string]string{"key": key})
	if err != nil {
		t.Fatal(err)
	}
	raw := jsontext.Value(in)
	return pkg.Run(t.Context(), pkghost.Call{Operation: "read", Input: raw, Digest: pkghost.Digest("read", raw)})
}

// TestBWSResolvesAndProtectsSecrets guards #200: resolves a Bitwarden Secrets
// Manager key end to end with host-side EncString decryption, refuses missing
// keys by name, sends the access token in the identity form body and the
// session token in Authorization: Bearer, scrubs all secret material from
// records, and fails on tampered MACs or HTTP errors.
func TestBWSResolvesAndProtectsSecrets(t *testing.T) {
	t.Run("resolves decrypted secret and scrubs credentials from records", func(t *testing.T) {
		fake := newFakeBWS(t)
		srv := httptest.NewServer(fake)
		t.Cleanup(srv.Close)

		pkg, rec := loadBWS(t, srv.URL)
		out, err := readKey(t, pkg, "DB_PASSWORD")
		if err != nil {
			t.Fatalf("read DB_PASSWORD: %v", err)
		}
		if out.Value != "super-secret-db-pass" || !out.Secret {
			t.Fatalf("output = %+v, want decrypted secret value", out)
		}
		if strings.Contains(fake.identityURL, clientSecret) || strings.Contains(fake.identityURL, accessToken) {
			t.Errorf("access token leaked into identity URL: %s", fake.identityURL)
		}
		if len(fake.apiAuthHeaders) != 2 {
			t.Fatalf("api calls = %d, want 2", len(fake.apiAuthHeaders))
		}
		for _, h := range fake.apiAuthHeaders {
			if h != "Bearer "+sessionToken {
				t.Errorf("Authorization header = %q, want Bearer session token", h)
			}
		}
		for _, r := range rec.records {
			blob := string(r.Request) + string(r.Response) + r.Error
			for _, sensitive := range []string{accessToken, clientSecret, "X8vbvA0bduihIDe/qrzIQQ==", sessionToken, "super-secret-db-pass"} {
				if strings.Contains(blob, sensitive) {
					t.Errorf("host record %s leaked %q", r.Function, sensitive)
				}
			}
		}
	})

	t.Run("missing key is refused by name", func(t *testing.T) {
		fake := newFakeBWS(t)
		srv := httptest.NewServer(fake)
		t.Cleanup(srv.Close)

		pkg, _ := loadBWS(t, srv.URL)
		out, err := readKey(t, pkg, "NO_SUCH_SECRET")
		if err == nil || !strings.Contains(err.Error(), "NO_SUCH_SECRET") || out.Value != "" {
			t.Fatalf("read missing key = (%+v, %v), want error naming NO_SUCH_SECRET", out, err)
		}
	})

	t.Run("tampered MAC on secret value fails lookup", func(t *testing.T) {
		fake := newFakeBWS(t)
		s := fake.secrets["aaaaaaa1-0000-0000-0000-000000000001"]
		s.valEnc = tamperMAC(t, s.valEnc)
		fake.secrets["aaaaaaa1-0000-0000-0000-000000000001"] = s
		srv := httptest.NewServer(fake)
		t.Cleanup(srv.Close)

		pkg, _ := loadBWS(t, srv.URL)
		out, err := readKey(t, pkg, "DB_PASSWORD")
		if err == nil || out.Value != "" {
			t.Fatalf("tampered secret MAC = (%+v, %v), want error and empty value", out, err)
		}
	})

	t.Run("tampered MAC on encrypted_payload fails lookup", func(t *testing.T) {
		fake := newFakeBWS(t)
		fake.encryptedPayload = tamperMAC(t, fake.encryptedPayload)
		srv := httptest.NewServer(fake)
		t.Cleanup(srv.Close)

		pkg, _ := loadBWS(t, srv.URL)
		out, err := readKey(t, pkg, "DB_PASSWORD")
		if err == nil || out.Value != "" {
			t.Fatalf("tampered payload MAC = (%+v, %v), want error and empty value", out, err)
		}
	})

	t.Run("failed fetch fails lookup without falling through", func(t *testing.T) {
		fake := newFakeBWS(t)
		fake.failStatus = http.StatusBadGateway
		srv := httptest.NewServer(fake)
		t.Cleanup(srv.Close)

		pkg, _ := loadBWS(t, srv.URL)
		out, err := readKey(t, pkg, "DB_PASSWORD")
		if err == nil || out.Value != "" {
			t.Fatalf("failed fetch = (%+v, %v), want error", out, err)
		}
	})
}
