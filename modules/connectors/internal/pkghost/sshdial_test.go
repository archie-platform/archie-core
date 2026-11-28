package pkghost_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
)

func newSigner(t *testing.T) (ssh.Signer, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_ = pub
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// sshServer answers exec requests with "ran: <command>" and exit status 3.
func sshServer(t *testing.T, host, client ssh.Signer) (addr string) {
	t.Helper()
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if string(key.Marshal()) != string(client.PublicKey().Marshal()) {
			return nil, context.Canceled
		}
		return nil, nil
	}}
	cfg.AddHostKey(host)
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c, cfg)
		}
	}()
	return l.Addr().String()
}

func serve(c net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range creqs {
				if r.Type != "exec" {
					_ = r.Reply(false, nil)
					continue
				}
				_ = r.Reply(true, nil)
				cmd := string(r.Payload[4:])
				_, _ = ch.Write([]byte("ran: " + cmd))
				_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 3})
				_ = ch.Close()
			}
		}()
	}
}

// TestSSHPinsTheHostKey guards the dial boundary for ssh: core signs in with
// the granted key and runs a command only against a server whose host key is
// the pinned one, by key line or by fingerprint.
func TestSSHPinsTheHostKey(t *testing.T) {
	host, _ := newSigner(t)
	other, _ := newSigner(t)
	client, clientPEM := newSigner(t)
	addr := sshServer(t, host, client)
	h, p, _ := net.SplitHostPort(addr)
	port := 0
	for _, c := range p {
		port = port*10 + int(c-'0')
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(host.PublicKey())))

	tests := []struct {
		name    string
		pin     string
		wantErr bool
	}{
		{"pinned key line", line, false},
		{"pinned fingerprint", ssh.FingerprintSHA256(host.PublicKey()), false},
		{"another host's key", strings.TrimSpace(string(ssh.MarshalAuthorizedKey(other.PublicKey()))), true},
		{"another host's fingerprint", ssh.FingerprintSHA256(other.PublicKey()), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			sess, err := pkghost.SSHClient{}.DialSSH(ctx, h, port, "ops", tt.pin, clientPEM)
			if tt.wantErr {
				if err == nil {
					_ = sess.Close()
					t.Fatal("connected to a server that isn't the pinned host")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sess.Close() }()
			got, err := sess.Exec(ctx, "uptime", 1024)
			if err != nil || got.Stdout != "ran: uptime" || got.Exit != 3 {
				t.Fatalf("result = %+v, err = %v", got, err)
			}
		})
	}
}
