package egress

import (
	"context"
	"fmt"
	"net"
	"strconv"
)

// Dialer returns a DialContext that reaches only the hosts allow names, for a
// client in this process that dials out itself rather than through the tunnel.
// The same rules hold as for the tunnel: a host named exactly may resolve to a
// private address, a wildcard match may not, and loopback is always refused.
func Dialer(allow []string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	r := rules{allow: compilePatterns(allow)}
	t := &Tunnel{rules: r}
	t.dial = t.dialGuarded
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := splitTarget(addr, 443)
		if err != nil {
			return nil, err
		}
		if !r.allows(host, port) {
			return nil, fmt.Errorf("egress to %s:%d is not allowed", host, port)
		}
		return t.dialGuarded(ctx, network, net.JoinHostPort(host, strconv.Itoa(port)))
	}
}
