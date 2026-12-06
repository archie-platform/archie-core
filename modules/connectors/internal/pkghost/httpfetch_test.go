package pkghost_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
)

// TestFetchPinsTheServersCertificate guards that a pinned server certificate
// decides the handshake: an installation whose server is self-signed can only
// reach it by naming that certificate, and naming another one must not let the
// request through.
func TestFetchPinsTheServersCertificate(t *testing.T) {
	serve := func() (*httptest.Server, []byte) {
		t.Helper()
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)
		return srv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	}
	request := func(srv *httptest.Server, pinned []byte) pkghost.FetchRequest {
		t.Helper()
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		return pkghost.FetchRequest{
			Method: http.MethodGet, URL: u, ServerCertPEM: pinned,
			Allow: func(*url.URL) bool { return true }, MaxResponse: 1 << 10,
		}
	}

	srv, pinned := serve()
	for _, tc := range []struct {
		name    string
		pinned  []byte
		wantErr string
	}{
		{name: "the server's own certificate", pinned: pinned},
		{name: "a certificate the server doesn't hold", pinned: selfSignedCertificate(t), wantErr: "the server presented a certificate other than the pinned one"},
		{name: "no pin", wantErr: "certificate signed by unknown authority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := pkghost.HTTPFetcher{}.Do(context.Background(), request(srv, tc.pinned))
			switch {
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("fetch err = %v, want %q", err, tc.wantErr)
			case tc.wantErr == "": //nolint:revive // the two cases are one behaviour
				if err != nil {
					t.Fatalf("fetch: %v", err)
				}
				if resp.Status != http.StatusOK || string(resp.Body) != "ok" {
					t.Fatalf("fetch returned %d %q, want 200 ok", resp.Status, resp.Body)
				}
			}
		})
	}
}

// selfSignedCertificate returns a PEM certificate no server in this test holds, so a pin
// that names it cannot match.
func selfSignedCertificate(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "other.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"other.example.com"},
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})
}
