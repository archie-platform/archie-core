// Package egress is the allow-list tunnel an extension's confined network
// namespace reaches its accepted hosts through.
package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// Tunnel is an allow-list forward proxy that never terminates TLS: CONNECT is
// spliced byte for byte to an admitted host, and absolute-form http requests
// are forwarded. Extensions get it rather than Proxy because they carry their
// own credentials and never trust the daemon CA.
type Tunnel struct {
	rules     rules
	dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	proxyFunc func(*http.Request) (*url.URL, error)
}

// NewTunnel admits the hosts allow names, in network-policy@1 form. A host
// named exactly may resolve to a private address, since the operator named
// it (a LAN forge); a wildcard match may not. Loopback is refused whatever
// is named: it would reach archie's own services.
func NewTunnel(allow []string) *Tunnel {
	t := &Tunnel{
		rules:     rules{allow: compilePatterns(allow)},
		proxyFunc: http.ProxyFromEnvironment,
	}
	t.dial = t.dialGuarded
	return t
}

func (t *Tunnel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defaultPort, hostport := 443, r.Host
	scheme := "https"
	if r.Method != http.MethodConnect {
		if !r.URL.IsAbs() || r.URL.Scheme != "http" {
			http.Error(w, "only CONNECT and absolute-form http requests are proxied", http.StatusBadRequest)
			return
		}
		defaultPort, hostport, scheme = 80, r.URL.Host, r.URL.Scheme
	}
	host, port, err := splitTarget(hostport, defaultPort)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	target := net.JoinHostPort(host, strconv.Itoa(port))
	if !t.rules.allows(host, port) {
		deny(w, r, "egress to "+target+" is not allowed")
		return
	}
	proxyURL, err := t.proxyFor(scheme, target)
	if err != nil {
		http.Error(w, "proxy lookup: "+err.Error(), http.StatusBadGateway)
		return
	}
	if proxyURL != nil && isLocalTarget(host) {
		deny(w, r, "egress to "+target+" is not allowed")
		return
	}
	if r.Method == http.MethodConnect {
		dialFn := t.dial
		if proxyURL != nil {
			dialFn = func(ctx context.Context, _, addr string) (net.Conn, error) {
				return dialViaProxy(ctx, addr, proxyURL)
			}
		}
		t.splice(w, r, target, dialFn)
		return
	}
	transport := &http.Transport{DialContext: t.dial}
	if proxyURL != nil {
		transport = &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	}
	rp := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Host = target
			pr.Out.Header.Del("Proxy-Connection")
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "upstream "+target+": "+err.Error(), http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

func (t *Tunnel) proxyFor(scheme, target string) (*url.URL, error) {
	if t.proxyFunc == nil {
		return nil, nil
	}
	return t.proxyFunc(&http.Request{URL: &url.URL{Scheme: scheme, Host: target}})
}

func isLocalTarget(host string) bool {
	norm := normalizeHost(host)
	if norm == "localhost" || strings.HasSuffix(norm, ".localhost") {
		return true
	}
	ip := net.ParseIP(norm)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

func dialViaProxy(ctx context.Context, target string, proxyURL *url.URL) (net.Conn, error) {
	if proxyURL.Scheme != "http" && proxyURL.Scheme != "https" {
		return nil, fmt.Errorf("unsupported proxy scheme %q", proxyURL.Scheme)
	}
	defaultPort := 80
	if proxyURL.Scheme == "https" {
		defaultPort = 443
	}
	host, port, err := splitTarget(proxyURL.Host, defaultPort)
	if err != nil {
		return nil, fmt.Errorf("proxy host: %w", err)
	}
	proxyAddr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &net.Dialer{Timeout: handshakeTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("dial proxy %s: %w", proxyAddr, err)
	}
	if proxyURL.Scheme == "https" {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("proxy tls handshake: %w", err)
		}
		conn = tlsConn
	}

	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: target},
		Host:   target,
		Header: make(http.Header),
	}
	if proxyURL.User != nil {
		creds := proxyURL.User.String()
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(creds)))
	}
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write proxy CONNECT: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read proxy CONNECT response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, fmt.Errorf("proxy CONNECT %s returned %s", target, resp.Status)
	}
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: io.MultiReader(br, conn)}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func (t *Tunnel) splice(w http.ResponseWriter, r *http.Request, target string, dialFn func(context.Context, string, string) (net.Conn, error)) {
	upstream, err := dialFn(r.Context(), "tcp", target)
	if err != nil {
		http.Error(w, "upstream "+target+": "+err.Error(), http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "connection cannot be tunnelled", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	defer func() { _ = client.Close(); _ = upstream.Close() }()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(upstream, buffered)
		closeWrite(upstream)
	})
	_, _ = io.Copy(client, upstream)
	closeWrite(client)
	wg.Wait()
}

// deny refuses a request. Go's client discards the body of a refused CONNECT
// and reports only the reason phrase, so for CONNECT the message is written
// as the reason phrase; otherwise a denial reads as a bare "Forbidden".
func deny(w http.ResponseWriter, r *http.Request, msg string) {
	hijacker, ok := w.(http.Hijacker)
	if r.Method != http.MethodConnect || !ok {
		http.Error(w, msg, http.StatusForbidden)
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 403 %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", msg)
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// dialGuarded applies the Proxy's upstream guard, counting a host the allow
// list names exactly as naming every address it resolves to.
func (t *Tunnel) dialGuarded(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	named := t.rules.namesHost(normalizeHost(host))
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	guardErr := fmt.Errorf("%s resolved to no address", host)
	for _, a := range addrs {
		if guardErr = guardUpstream(a.IP, named); guardErr != nil {
			continue
		}
		return (&net.Dialer{Timeout: handshakeTimeout}).DialContext(ctx, network, net.JoinHostPort(a.IP.String(), port))
	}
	return nil, guardErr
}
