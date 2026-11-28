package host

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	sepb "github.com/archie-platform/archie-core/internal/contracts/secretengine/v1"
)

type testEnginePlugin struct {
	goplugin.NetRPCUnsupportedPlugin
}

func (*testEnginePlugin) GRPCServer(*goplugin.GRPCBroker, *grpc.Server) error {
	return errors.New("server not used")
}

func (*testEnginePlugin) GRPCClient(_ context.Context, _ *goplugin.GRPCBroker, conn *grpc.ClientConn) (any, error) {
	return sepb.NewSecretEngineServiceClient(conn), nil
}

type fakeEngineServer struct {
	sepb.UnimplementedSecretEngineServiceServer
}

func (*fakeEngineServer) Describe(context.Context, *sepb.DescribeRequest) (*sepb.DescribeResponse, error) {
	return &sepb.DescribeResponse{Version: "9.9.9"}, nil
}

// TestRemoteGRPCRequiresMTLSAndEnforcesTrust guards Kubernetes remote extension
// routing: plaintext TCP and untrusted server certs fail closed, while mTLS
// endpoints and unix sidecar sockets dispense working gRPC clients.
func TestRemoteGRPCRequiresMTLSAndEnforcesTrust(t *testing.T) {
	dir := t.TempDir()
	trusted := generateTestPKI(t, dir, "trusted")
	untrusted := generateTestPKI(t, dir, "untrusted")

	// Plaintext TCP endpoints must be refused when mTLS certs are missing.
	h := NewHost(slog.New(slog.DiscardHandler))
	if err := h.UseRemotes(RemoteConfig{
		Endpoints: map[string]RemoteEndpoint{"vault": {Address: "127.0.0.1:9443"}},
	}); err == nil {
		t.Fatal("UseRemotes accepted TCP endpoint without mTLS credentials")
	}

	// Relative/traversal unix socket paths must be rejected.
	if err := h.UseRemotes(RemoteConfig{
		Endpoints: map[string]RemoteEndpoint{"bad": {Address: "unix://../escape.sock"}},
	}); err == nil {
		t.Fatal("UseRemotes accepted non-clean unix socket path")
	}

	// Start an mTLS gRPC server using the trusted PKI.
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{trusted.serverCert},
		ClientCAs:    trusted.pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS13,
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS)))
	sepb.RegisterSecretEngineServiceServer(srv, &fakeEngineServer{})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)

	// Start a second server with an untrusted certificate.
	untrustedSrv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{untrusted.serverCert},
		MinVersion:   tls.VersionTLS13,
	})))
	sepb.RegisterSecretEngineServiceServer(untrustedSrv, &fakeEngineServer{})
	uln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = untrustedSrv.Serve(uln) }()
	t.Cleanup(untrustedSrv.Stop)

	// Start a unix sidecar socket server.
	sockPath := filepath.Join(dir, "sidecar.sock")
	sln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	sidecarSrv := grpc.NewServer()
	sepb.RegisterSecretEngineServiceServer(sidecarSrv, &fakeEngineServer{})
	go func() { _ = sidecarSrv.Serve(sln) }()
	t.Cleanup(sidecarSrv.Stop)

	if err := h.UseRemotes(RemoteConfig{
		RequireRemote: true,
		TLS:           trusted.clientTLS,
		Endpoints: map[string]RemoteEndpoint{
			"vault":     {Address: ln.Addr().String(), ServerName: "extension.local"},
			"untrusted": {Address: uln.Addr().String(), ServerName: "extension.local"},
			"sidecar":   {Address: "unix://" + sockPath},
		},
	}); err != nil {
		t.Fatalf("UseRemotes: %v", err)
	}

	// 1. Trusted mTLS endpoint works and Alive reflects Stop.
	raw, err := h.Start(context.Background(), Spec{Name: "vault"}, "secretengine", &testEnginePlugin{})
	if err != nil {
		t.Fatalf("Start remote vault: %v", err)
	}
	client, ok := raw.(sepb.SecretEngineServiceClient)
	if !ok {
		t.Fatalf("unexpected client type %T", raw)
	}
	desc, err := client.Describe(context.Background(), &sepb.DescribeRequest{})
	if err != nil || desc.GetVersion() != "9.9.9" {
		t.Fatalf("Describe over mTLS = (%v, %v), want 9.9.9", desc, err)
	}
	if !h.Alive("vault") {
		t.Fatal("Alive(vault) = false, want true")
	}
	h.Stop("vault")
	if h.Alive("vault") {
		t.Fatal("Alive(vault) = true after Stop")
	}

	// 2. Untrusted server cert fails TLS verification on RPC.
	rawBad, err := h.Start(context.Background(), Spec{Name: "untrusted"}, "secretengine", &testEnginePlugin{})
	if err != nil {
		t.Fatalf("Start untrusted: %v", err)
	}
	badClient, ok := rawBad.(sepb.SecretEngineServiceClient)
	if !ok {
		t.Fatalf("unexpected client type %T", rawBad)
	}
	if _, err := badClient.Describe(context.Background(), &sepb.DescribeRequest{}); err == nil {
		t.Fatal("expected TLS failure against untrusted server")
	}

	// 3. Unix sidecar socket works.
	rawSidecar, err := h.Start(context.Background(), Spec{Name: "sidecar"}, "secretengine", &testEnginePlugin{})
	if err != nil {
		t.Fatalf("Start sidecar: %v", err)
	}
	sidecarClient, ok := rawSidecar.(sepb.SecretEngineServiceClient)
	if !ok {
		t.Fatalf("unexpected client type %T", rawSidecar)
	}
	if desc, err := sidecarClient.Describe(context.Background(), &sepb.DescribeRequest{}); err != nil || desc.GetVersion() != "9.9.9" {
		t.Fatalf("Describe over unix = (%v, %v)", desc, err)
	}

	// 4. An unmapped extension fails closed when RequireRemote is true, and the
	// refusal names both runtimes so an operator sees what is missing.
	_, err = h.Start(context.Background(), Spec{Name: "local-only"}, "secretengine", &testEnginePlugin{})
	if err == nil || !strings.Contains(err.Error(), "local subprocess execution is disabled") || !strings.Contains(err.Error(), "remote gRPC") {
		t.Fatalf("expected a fail-closed refusal naming both runtimes, got %v", err)
	}
}

type testPKI struct {
	pool       *x509.CertPool
	serverCert tls.Certificate
	clientTLS  RemoteTLS
}

func generateTestPKI(t *testing.T, dir, prefix string) testPKI {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: prefix + "-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(dir, prefix+"-ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	serverCert, _, _ := issueCert(t, dir, prefix+"-server", caCert, caKey, "extension.local", x509.ExtKeyUsageServerAuth)
	_, certFile, keyFile := issueCert(t, dir, prefix+"-client", caCert, caKey, "archie-core", x509.ExtKeyUsageClientAuth)
	return testPKI{
		pool:       pool,
		serverCert: serverCert,
		clientTLS:  RemoteTLS{CAFile: caFile, CertFile: certFile, KeyFile: keyFile},
	}
}

func issueCert(t *testing.T, dir, name string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, cn string, usage x509.ExtKeyUsage) (tls.Certificate, string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	certFile := filepath.Join(dir, name+".crt")
	keyFile := filepath.Join(dir, name+".key")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return tlsCert, certFile, keyFile
}
