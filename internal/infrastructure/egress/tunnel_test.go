package egress

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestTunnelDenialNamesTargetToGoClients(t *testing.T) {
	proxy := httptest.NewServer(NewTunnel([]string{"api.example.com"}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://denied.example.com/archive.tar.gz", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("request to a denied host succeeded")
	}
	if !strings.Contains(err.Error(), "egress to denied.example.com:443 is not allowed") {
		t.Fatalf("error does not name the denied target: %v", err)
	}
}
