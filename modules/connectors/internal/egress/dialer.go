// Package egress is the allow-list a client in this process reaches its
// accepted hosts through: a host named exactly may resolve to a private
// address, a wildcard match may not, and loopback and unspecified addresses
// are always refused.
package egress

import (
	"context"
	"fmt"
	"net"
	"strconv"
)

// Dialer returns a DialContext that reaches only the hosts allow names.
func Dialer(allow []string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &guarded{rules: rules{allow: compilePatterns(allow)}}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := splitTarget(addr, 443)
		if err != nil {
			return nil, err
		}
		if !d.rules.allows(host, port) {
			return nil, fmt.Errorf("egress to %s:%d is not allowed", host, port)
		}
		return d.dial(ctx, network, net.JoinHostPort(host, strconv.Itoa(port)))
	}
}

// guarded resolves a host and dials an address the allow list admits, counting
// a host the list names exactly as naming every address it resolves to.
type guarded struct {
	rules rules
}

func (d *guarded) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	named := d.rules.namesHost(normalizeHost(host))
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
