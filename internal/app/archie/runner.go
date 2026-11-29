package archie

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/runners"
)

// RunnerConfig is the configuration of `archie runner`. It lives on the
// runner's host, because the target credentials it holds must never reach the
// server.
type RunnerConfig struct {
	// Server is the archie server's base URL. The runner only connects out to it.
	Server string `toml:"server"`
	// Name is what the runner calls itself when it registers.
	Name string `toml:"name"`
	// RegistrationToken is spent once, on the first start. Remove it afterwards.
	RegistrationToken string `toml:"registration_token"`
	// CredentialFile is where the runner keeps its credential after
	// registering. It defaults to runner-credential in the state directory.
	CredentialFile string `toml:"credential_file"`
	// WaitRaw is how long one lease request waits for a job, such as "25s".
	WaitRaw string        `toml:"wait"`
	Wait    time.Duration `toml:"-"`
	// Installations holds the settings and credentials this host keeps for each
	// installation that runs here, keyed by installation ID.
	Installations map[string]RunnerInstallation `toml:"installations"`
}

// RunnerInstallation is what the runner's host holds for one installation.
type RunnerInstallation struct {
	Settings map[string]string `toml:"settings"`
	Secrets  map[string]string `toml:"secrets"`
}

// DefaultRunnerConfigPath is runner.toml beside the server's config file.
func DefaultRunnerConfigPath() string {
	return filepath.Join(filepath.Dir(DefaultConfigPath()), "runner.toml")
}

// LoadRunnerConfig reads and checks the runner configuration at path.
func LoadRunnerConfig(path string) (RunnerConfig, error) {
	var cfg RunnerConfig
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return RunnerConfig{}, fmt.Errorf("read runner config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return RunnerConfig{}, fmt.Errorf("runner config %s: unknown key %s", path, undecoded[0])
	}
	if cfg.Server == "" {
		return RunnerConfig{}, errors.New("runner config: server is required")
	}
	if cfg.Name == "" {
		host, err := os.Hostname()
		if err != nil {
			host = "runner"
		}
		cfg.Name = host
	}
	if cfg.CredentialFile == "" {
		cfg.CredentialFile = filepath.Join(DefaultStateDir(), "runner-credential")
	}
	if cfg.WaitRaw != "" {
		if cfg.Wait, err = time.ParseDuration(cfg.WaitRaw); err != nil {
			return RunnerConfig{}, fmt.Errorf("runner config: wait: %w", err)
		}
	}
	for id := range cfg.Installations {
		if strings.TrimSpace(id) == "" {
			return RunnerConfig{}, errors.New("runner config: an installation needs its ID as the table name")
		}
	}
	return cfg, nil
}

// RunRunner runs a remote runner from the config at path until ctx ends.
func RunRunner(ctx context.Context, path string) error {
	cfg, err := LoadRunnerConfig(path)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "archie-runner", "version", buildinfo.Version)
	installs := make(map[string]connectors.LocalConfig, len(cfg.Installations))
	for id, in := range cfg.Installations {
		installs[id] = connectors.LocalConfig{Settings: in.Settings, Secrets: in.Secrets}
	}
	client, err := runners.NewClient(runners.ClientConfig{
		Server: cfg.Server, Name: cfg.Name, RegistrationToken: cfg.RegistrationToken,
		CredentialFile: cfg.CredentialFile, Wait: cfg.Wait, Installations: installs,
	}, log)
	if err != nil {
		return err
	}
	return client.Run(ctx)
}
