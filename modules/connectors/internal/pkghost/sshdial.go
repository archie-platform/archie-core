package pkghost

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// SSHClient is the SSHDialer that goes out over the network. It pins the host
// key and runs one command at a time on an exec channel: it never opens a
// shell, forwards a port or starts a file transfer.
type SSHClient struct{}

// DialSSH connects, checks the server's key against hostKey and signs in with
// privateKey.
func (SSHClient) DialSSH(ctx context.Context, host string, port int, user, hostKey string, privateKey []byte) (SSHSession, error) {
	signer, err := ssh.ParsePrivateKey(privateKey)
	if err != nil {
		return nil, errors.New("the auth secret is not an SSH private key")
	}
	check, algorithms, err := pinnedHostKey(hostKey)
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: check, HostKeyAlgorithms: algorithms, Timeout: 30 * time.Second,
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	// The handshake can't be cancelled, so it runs under the call's deadline.
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return &sshSession{client: ssh.NewClient(c, chans, reqs)}, nil
}

// pinnedHostKey accepts an OpenSSH public key line or a SHA256 fingerprint.
func pinnedHostKey(pin string) (ssh.HostKeyCallback, []string, error) {
	pin = strings.TrimSpace(pin)
	if fp, ok := strings.CutPrefix(pin, "SHA256:"); ok {
		return func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got := strings.TrimPrefix(ssh.FingerprintSHA256(key), "SHA256:")
			if subtle.ConstantTimeCompare([]byte(got), []byte(fp)) != 1 {
				return errors.New("the host key is not the pinned one")
			}
			return nil
		}, nil, nil
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pin))
	if err != nil {
		return nil, nil, errors.New("the pinned host key is neither an OpenSSH public key nor a SHA256 fingerprint")
	}
	return ssh.FixedHostKey(key), []string{key.Type()}, nil
}

type sshSession struct{ client *ssh.Client }

func (s *sshSession) Close() error { return s.client.Close() }

// capped keeps at most limit+1 bytes, so a caller can tell a full output from
// one that was cut.
type capped struct {
	buf   bytes.Buffer
	limit int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.limit + 1 - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// Exec runs command on an exec channel and stops it when ctx ends.
func (s *sshSession) Exec(ctx context.Context, command string, maxOutput int) (SSHResult, error) {
	sess, err := s.client.NewSession()
	if err != nil {
		return SSHResult{}, err
	}
	defer func() { _ = sess.Close() }()
	stdout, stderr := &capped{limit: maxOutput}, &capped{limit: maxOutput}
	sess.Stdout, sess.Stderr = stdout, stderr
	done := make(chan error, 1)
	go func() { done <- sess.Run(command) }()
	select {
	case <-ctx.Done():
		_ = sess.Close()
		return SSHResult{}, ctx.Err()
	case err := <-done:
		res := SSHResult{Stdout: stdout.buf.String(), Stderr: stderr.buf.String()}
		if exit, ok := errors.AsType[*ssh.ExitError](err); ok {
			res.Exit = exit.ExitStatus()
			return res, nil
		}
		if err != nil {
			return SSHResult{}, fmt.Errorf("run command: %w", err)
		}
		return res, nil
	}
}
