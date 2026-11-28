package egress

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestTunnelEnforcesAllowListBeforeCorporateProxy guards that disallowed hosts
// and loopback targets are denied before dialing any corporate proxy, while
// allowed hosts chain CONNECT with Proxy-Authorization end-to-end.
func TestTunnelEnforcesAllowListBeforeCorporateProxy(t *testing.T) {
	var proxyHits atomic.Int32
	var seenAuth atomic.Value
	var seenTarget atomic.Value

	// Upstream echo server connected to by the corporate proxy.
	var lc net.ListenConfig
	echoLn, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = echoLn.Close() }()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// Local test corporate HTTP CONNECT proxy.
	corpProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		seenAuth.Store(r.Header.Get("Proxy-Authorization"))
		seenTarget.Store(r.Host)
		if r.Method != http.MethodConnect {
			http.Error(w, "want CONNECT", http.StatusMethodNotAllowed)
			return
		}
		up, err := (&net.Dialer{Timeout: time.Second}).DialContext(r.Context(), "tcp", echoLn.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = up.Close()
			return
		}
		cli, brw, err := hj.Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		defer func() { _ = cli.Close(); _ = up.Close() }()
		_, _ = cli.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() { _, _ = io.Copy(up, brw); closeWrite(up) }()
		_, _ = io.Copy(cli, up)
	}))
	defer corpProxy.Close()

	proxyURL, err := url.Parse(corpProxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL.User = url.UserPassword("svc", "s3cr3t") //nolint:gosec // test fixture for Proxy-Authorization header

	tun := NewTunnel([]string{"api.example.com:443", "127.0.0.1:443"})
	tun.proxyFunc = func(req *http.Request) (*url.URL, error) {
		if strings.HasPrefix(req.URL.Host, "direct.example.com:") {
			return nil, nil
		}
		return proxyURL, nil
	}
	srv := httptest.NewServer(tun)
	defer srv.Close()
	srvURL, _ := url.Parse(srv.URL)

	// 1. Disallowed host must fail with 403 and never touch the corporate proxy.
	res, err := sendConnect(srvURL.Host, "blocked.example.com:443")
	if err != nil {
		t.Fatalf("blocked CONNECT: %v", err)
	}
	if !strings.HasPrefix(res, "HTTP/1.1 403 ") {
		t.Fatalf("blocked CONNECT status = %q, want 403", res)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("corporate proxy was contacted %d times for disallowed host", proxyHits.Load())
	}

	// 2. Loopback host must fail with 403 even if named in allow-list.
	res, err = sendConnect(srvURL.Host, "127.0.0.1:443")
	if err != nil {
		t.Fatalf("loopback CONNECT: %v", err)
	}
	if !strings.HasPrefix(res, "HTTP/1.1 403 ") {
		t.Fatalf("loopback CONNECT status = %q, want 403", res)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("corporate proxy was contacted %d times for loopback host", proxyHits.Load())
	}

	// 3. Allowed host chains CONNECT through the corporate proxy with Basic auth.
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", srvURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "CONNECT api.example.com:443 HTTP/1.1\r\nHost: api.example.com:443\r\n\r\n")
	buf := make([]byte, 128)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(buf[:n]), "HTTP/1.1 200 ") {
		t.Fatalf("allowed CONNECT = %q, want 200", string(buf[:n]))
	}
	_, _ = io.WriteString(conn, "ping")
	n, err = conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "ping" {
		t.Fatalf("echoed = %q, want ping", string(buf[:n]))
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("svc:s3cr3t"))
	if got, _ := seenAuth.Load().(string); got != wantAuth {
		t.Fatalf("Proxy-Authorization = %q, want %q", got, wantAuth)
	}
	if got, _ := seenTarget.Load().(string); got != "api.example.com:443" {
		t.Fatalf("proxied target = %q, want api.example.com:443", got)
	}
}

func sendConnect(proxyAddr, target string) (string, error) {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", proxyAddr)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
		return "", err
	}
	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	if err != nil && n == 0 {
		return "", err
	}
	return string(buf[:n]), nil
}
