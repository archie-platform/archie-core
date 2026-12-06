package pkghost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// HTTPFetcher is the Fetcher that goes out over HTTP. A redirect is followed
// only to a host the request allows, so a granted host can't bounce a package
// to one it was never granted.
type HTTPFetcher struct{}

// Do performs r.
func (HTTPFetcher) Do(ctx context.Context, r FetchRequest) (FetchResponse, error) {
	tlsConfig, err := tlsConfig(r.ClientCertPEM, r.ServerCertPEM)
	if err != nil {
		return FetchResponse{}, err
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 10 * time.Second, TLSClientConfig: tlsConfig,
	}
	client := &http.Client{
		Transport: transport, Timeout: time.Minute,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			if !r.Allow(next.URL) {
				return fmt.Errorf("redirect to %s: %w", next.URL.Hostname(), ErrNotGranted)
			}
			return nil
		},
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, r.Method, r.URL.String(), bytes.NewReader(r.Body))
	if err != nil {
		return FetchResponse{}, err
	}
	for k, v := range r.Header {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req) //nolint:gosec // the URL was checked against the manifest's grants
	if err != nil {
		return FetchResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(r.MaxResponse)+1))
	if err != nil {
		return FetchResponse{}, err
	}
	header := make(map[string]string, len(resp.Header))
	for k := range resp.Header {
		header[k] = resp.Header.Get(k)
	}
	return FetchResponse{Status: resp.StatusCode, Header: header, Body: body}, nil
}

// tlsConfig is the handshake a request needs: the client certificate an
// installation granted, the server certificate it pinned, or both. With neither
// the host's trust store decides, so there is no config at all.
func tlsConfig(clientPEM, serverPEM []byte) (*tls.Config, error) {
	if len(clientPEM) == 0 && len(serverPEM) == 0 {
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if len(clientPEM) > 0 {
		cert, err := tls.X509KeyPair(clientPEM, clientPEM)
		if err != nil {
			return nil, fmt.Errorf("client certificate: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	if len(serverPEM) > 0 {
		// A pinned certificate is the server's own, so there is no chain to
		// verify against a trust store: the presented certificate must be it.
		pinned, err := firstCertificate(serverPEM)
		if err != nil {
			return nil, fmt.Errorf("server certificate: %w", err)
		}
		cfg.InsecureSkipVerify = true //nolint:gosec // the server certificate is pinned in VerifyConnection
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !bytes.Equal(cs.PeerCertificates[0].Raw, pinned.Raw) {
				return errors.New("the server presented a certificate other than the pinned one")
			}
			return nil
		}
	}
	return cfg, nil
}

// firstCertificate reads the first certificate in a PEM block.
func firstCertificate(pemBytes []byte) (*x509.Certificate, error) {
	for {
		var block *pem.Block
		block, pemBytes = pem.Decode(pemBytes)
		if block == nil {
			return nil, errors.New("no PEM certificate")
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		return x509.ParseCertificate(block.Bytes)
	}
}

// certFingerprint is the hex SHA-256 of a PEM certificate, the form `incus
// config trust list` shows, so an operator can match what core pinned against
// what the server presents.
func certFingerprint(pemBytes []byte) (string, error) {
	cert, err := firstCertificate(pemBytes)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:]), nil
}
