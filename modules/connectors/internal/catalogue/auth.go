package catalogue

import (
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"oras.land/oras-go/v2/registry/remote/auth"
)

// RegistryAuth configures authentication for private OCI extension registries.
type RegistryAuth struct {
	Username string
	Password string
	AuthFile string
}

// Empty reports whether no registry authentication settings are configured.
func (a RegistryAuth) Empty() bool {
	return strings.TrimSpace(a.Username) == "" &&
		strings.TrimSpace(a.Password) == "" &&
		strings.TrimSpace(a.AuthFile) == ""
}

type dockerConfig struct {
	Auths map[string]dockerAuthEntry `json:"auths"`
}

type dockerAuthEntry struct {
	Auth          string `json:"auth"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identitytoken"`
}

// CredentialFunc validates the configured authentication settings and returns
// an oras credential resolver. A zero RegistryAuth yields nil with no error.
func (a RegistryAuth) CredentialFunc() (auth.CredentialFunc, error) {
	if a.Empty() {
		return nil, nil
	}
	user := strings.TrimSpace(a.Username)
	pass := a.Password
	if (user != "") != (pass != "") {
		return nil, errors.New("catalogue registry username and password must be set together")
	}

	var byHost map[string]auth.Credential
	if path := strings.TrimSpace(a.AuthFile); path != "" {
		var err error
		byHost, err = loadDockerAuths(path)
		if err != nil {
			return nil, err
		}
	}

	return func(_ context.Context, hostport string) (auth.Credential, error) {
		if user != "" {
			return auth.Credential{Username: user, Password: pass}, nil
		}
		if len(byHost) == 0 {
			return auth.EmptyCredential, nil
		}
		key := normaliseRegistryKey(hostport)
		if cred, ok := byHost[key]; ok {
			return cred, nil
		}
		if key == "registry-1.docker.io" {
			if cred, ok := byHost["index.docker.io"]; ok {
				return cred, nil
			}
		}
		return auth.EmptyCredential, nil
	}, nil
}

func loadDockerAuths(path string) (map[string]auth.Credential, error) {
	raw, err := os.ReadFile(filepath.Clean(path)) //nolint:gosec // operator-configured Docker auth file path
	if err != nil {
		return nil, fmt.Errorf("read catalogue auth file %s: %w", path, err)
	}
	var cfg dockerConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse catalogue auth file %s: %w", path, err)
	}
	out := make(map[string]auth.Credential, len(cfg.Auths))
	for rawHost, entry := range cfg.Auths {
		host := normaliseRegistryKey(rawHost)
		if host == "" {
			continue
		}
		cred, err := decodeDockerAuth(host, entry)
		if err != nil {
			return nil, fmt.Errorf("catalogue auth file %s: %w", path, err)
		}
		if cred != auth.EmptyCredential {
			out[host] = cred
		}
	}
	return out, nil
}

func decodeDockerAuth(host string, entry dockerAuthEntry) (auth.Credential, error) {
	if entry.Username != "" || entry.Password != "" {
		return auth.Credential{Username: entry.Username, Password: entry.Password}, nil
	}
	if entry.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Auth))
		if err != nil {
			return auth.EmptyCredential, fmt.Errorf("registry %s: invalid base64 auth: %w", host, err)
		}
		user, pass, ok := strings.Cut(string(decoded), ":")
		if !ok {
			return auth.EmptyCredential, fmt.Errorf("registry %s: auth entry must be username:password", host)
		}
		return auth.Credential{Username: user, Password: pass}, nil
	}
	if entry.IdentityToken != "" {
		return auth.Credential{RefreshToken: entry.IdentityToken}, nil
	}
	return auth.EmptyCredential, nil
}

func normaliseRegistryKey(raw string) string {
	key := strings.TrimSpace(raw)
	if key == "" {
		return ""
	}
	if strings.Contains(key, "://") {
		if u, err := url.Parse(key); err == nil && u.Host != "" {
			return strings.ToLower(u.Host)
		}
	}
	host, _, _ := strings.Cut(key, "/")
	return strings.ToLower(strings.TrimSpace(host))
}
