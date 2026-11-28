package pkghost

import (
	"bytes"
	"context"
	"crypto/tls"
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
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 10 * time.Second}
	if len(r.ClientCertPEM) > 0 {
		cert, err := tls.X509KeyPair(r.ClientCertPEM, r.ClientCertPEM)
		if err != nil {
			return FetchResponse{}, fmt.Errorf("client certificate: %w", err)
		}
		transport.TLSClientConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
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
