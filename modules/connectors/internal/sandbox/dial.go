package sandbox

import (
	"errors"
	"fmt"
	"strings"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
)

// DialConfig locates and authenticates against an OpenShell gateway. Token
// comes from core's sealed store and is never exposed to packages or sandboxes.
type DialConfig struct {
	Address  string
	Token    string
	CAFile   string
	CertFile string
	KeyFile  string
}

// DialOpenShell creates an OpenShell v1 Client configured from cfg.
func DialOpenShell(cfg DialConfig) (*v1.Client, error) {
	if strings.TrimSpace(cfg.Address) == "" {
		return nil, errors.New("openshell gateway address is required")
	}
	auth := v1.NoAuth()
	if cfg.Token != "" {
		auth = v1.StaticToken(cfg.Token)
	}
	var tlsCfg *v1.TLSConfig
	if cfg.CAFile != "" || cfg.CertFile != "" || cfg.KeyFile != "" {
		tlsCfg = &v1.TLSConfig{
			CAFile:   cfg.CAFile,
			CertFile: cfg.CertFile,
			KeyFile:  cfg.KeyFile,
		}
	}
	client, err := v1.NewClient(v1.Config{
		Address: cfg.Address,
		Auth:    auth,
		TLS:     tlsCfg,
	})
	if err != nil {
		return nil, fmt.Errorf("openshell gateway %s: %w", cfg.Address, err)
	}
	return client, nil
}
