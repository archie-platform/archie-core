package archie

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/BurntSushi/toml"

	"github.com/archie-platform/archie-core/internal/platform/deletions"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
)

const defaultShutdownGrace = 30 * time.Second

// Config is the bootstrap configuration: only what the binary needs before it
// can reach its database. Everything else is a setting in the control plane.
type Config struct {
	// Listen is the main HTTP server address.
	Listen string `toml:"listen"`
	// MetricsListen is an optional internal listen address for Prometheus /metrics.
	MetricsListen string         `toml:"metrics_listen"`
	Database      DatabaseConfig `toml:"database"`
	// AdminTokenSHA256 is the hex SHA-256 of the bootstrap admin token that
	// guards /api/ until identities exist. The token itself is never stored.
	AdminTokenSHA256 string `toml:"admin_token_sha256"`
	// AgeIdentity ("AGE-SECRET-KEY-1...") seals and opens the credentials
	// Archie keeps. Losing it loses them, unless a backup recipient's key
	// survives.
	AgeIdentity string `toml:"age_identity"`
	// AgeBackupRecipients ("age1...") can also open every sealed credential.
	AgeBackupRecipients []string `toml:"age_backup_recipients"`
	// StateDir is where the binary keeps state outside the database, including
	// the record of deletions a restore has to apply again. It defaults to
	// ${XDG_DATA_HOME:-~/.local/share}/archie, where the other archie binaries
	// keep their state unless an instance name is set. A leading ~ is the home
	// directory, and a relative path is refused: the restore that reads this
	// directory runs as another process.
	StateDir string `toml:"state_dir"`
	// ShutdownGraceRaw sets how long SIGTERM waits for active requests to finish.
	ShutdownGraceRaw string              `toml:"shutdown_grace"`
	ShutdownGrace    time.Duration       `toml:"-"`
	Catalogue        CatalogueConfig     `toml:"catalogue"`
	SecretEngines    SecretEnginesConfig `toml:"secret_engines"`
	Sandbox          SandboxConfig       `toml:"sandbox"`
}

// CatalogueConfig overrides the default extension catalogue source and disables
// periodic update polling in air-gapped environments.
type CatalogueConfig struct {
	Location          string `toml:"location"`
	PublicKey         string `toml:"public_key"`
	DisableAutoUpdate bool   `toml:"disable_auto_update"`
	Username          string `toml:"username"`
	Password          string `toml:"password"`
	AuthFile          string `toml:"auth_file"`
}

// Auth returns the OCI registry authentication settings configured for the
// extension catalogue.
func (c CatalogueConfig) Auth() connectors.CatalogueAuth {
	return connectors.CatalogueAuth{
		Username: c.Username,
		Password: c.Password,
		AuthFile: c.AuthFile,
	}
}

// SecretEnginesConfig configures the secret engines compiled into core.
type SecretEnginesConfig struct {
	Age AgeEngineConfig `toml:"age"`
}

// AgeEngineConfig is the age engine: the encrypted file of key=value lines it
// resolves references from, and the identity file that opens it. That identity
// is not age_identity, which seals the credential store.
type AgeEngineConfig struct {
	File         string `toml:"file"`
	IdentityFile string `toml:"identity_file"`
}

// Configured reports whether the age engine is set up.
func (a AgeEngineConfig) Configured() bool { return a.File != "" || a.IdentityFile != "" }

// SandboxConfig configures core's sandbox host, accepted image authority, and
// OpenShell gateway client.
type SandboxConfig struct {
	AgentImage     string          `toml:"agent_image"`
	ScriptImage    string          `toml:"script_image"`
	ServicesHost   string          `toml:"services_host"`
	MaxLifetimeRaw string          `toml:"max_lifetime"`
	MaxLifetime    time.Duration   `toml:"-"`
	OpenShell      OpenShellConfig `toml:"openshell"`
}

// OpenShellConfig configures core's connection to the OpenShell gateway.
// Bootstrap tokens supplied via Token or ARCHIE_OPENSHELL_TOKEN_FILE are sealed
// into core's credential store and resolved from there afterwards.
type OpenShellConfig struct {
	Address         string `toml:"address"`
	Workspace       string `toml:"workspace"`
	Instance        string `toml:"instance"`
	TokenCredential string `toml:"token_credential"`
	Token           string `toml:"token"`
	CAFile          string `toml:"ca_file"`
	CertFile        string `toml:"cert_file"`
	KeyFile         string `toml:"key_file"`
}

func (s SandboxConfig) toConnectorsConfig() connectors.SandboxConfig {
	cfg := connectors.SandboxConfig{
		Authority: sandbox.ImageAuthority{
			Agent:  s.AgentImage,
			Script: s.ScriptImage,
		},
		ServicesHost: s.ServicesHost,
		MaxLifetime:  s.MaxLifetime,
	}
	if s.OpenShell.Address != "" {
		cfg.OpenShell = &connectors.OpenShellConfig{
			Address:         s.OpenShell.Address,
			Workspace:       s.OpenShell.Workspace,
			Instance:        s.OpenShell.Instance,
			TokenCredential: s.OpenShell.TokenCredential,
			CAFile:          s.OpenShell.CAFile,
			CertFile:        s.OpenShell.CertFile,
			KeyFile:         s.OpenShell.KeyFile,
		}
	}
	return cfg
}

// DatabaseConfig holds the two connection URLs. The owner runs migrations at
// boot (or via `archie migrate`) and nothing else; the runtime URL never holds
// DDL rights.
type DatabaseConfig struct {
	URL      string `toml:"url"`
	OwnerURL string `toml:"owner_url"`
}

var adminHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// writeFileAtomic replaces path atomically, so a crash leaves either the old file
// or the new one.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	name := file.Name()
	defer func() { _ = os.Remove(name) }()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// DatabaseHost is the host a database URL names, without credentials or the
// database name. It is what the dashboard shows.
func DatabaseHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// DefaultConfigPath is ${XDG_CONFIG_HOME:-~/.config}/archie/config.toml.
func DefaultConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return filepath.Join("archie", "config.toml")
	}
	return filepath.Join(dir, "archie", "config.toml")
}

// DefaultStateDir is ${XDG_DATA_HOME:-~/.local/share}/archie, or the instance's
// directory when ARCHIE_INSTANCE names one, resolved the way every archie binary
// resolves it.
func DefaultStateDir() string {
	dir, err := deletions.Dir("")
	if err != nil {
		return filepath.Join("archie", "state")
	}
	return dir
}

// NewAgeIdentity writes a new age identity to w, for a config's age_identity.
func NewAgeIdentity(w io.Writer) error {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return fmt.Errorf("generate age identity: %w", err)
	}
	_, err = fmt.Fprintln(w, id.String())
	return err
}

// LoadConfig reads and validates the bootstrap config at path (when non-empty)
// and applies ARCHIE_* and ARCHIE_*_FILE environment overrides.
func LoadConfig(path string) (Config, error) {
	cfg := Config{
		Listen:        "127.0.0.1:8080",
		StateDir:      DefaultStateDir(),
		ShutdownGrace: defaultShutdownGrace,
	}
	if err := decodeConfig(path, &cfg); err != nil {
		return Config{}, err
	}
	if cfg.ShutdownGraceRaw != "" {
		d, err := time.ParseDuration(cfg.ShutdownGraceRaw)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("config %s: shutdown_grace must be a positive duration", configLabel(path))
		}
		cfg.ShutdownGrace = d
	}
	if cfg.Sandbox.MaxLifetimeRaw != "" {
		d, err := time.ParseDuration(cfg.Sandbox.MaxLifetimeRaw)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("config %s: sandbox.max_lifetime must be a positive duration", configLabel(path))
		}
		cfg.Sandbox.MaxLifetime = d
	}
	dir, err := deletions.Dir(cfg.StateDir)
	if err != nil {
		return Config{}, fmt.Errorf("config %s: %w", configLabel(path), err)
	}
	cfg.StateDir = dir
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", configLabel(path), err)
	}
	return cfg, nil
}

// LoadMigrateConfig loads only the database configuration required by `archie
// migrate`, so migration jobs never need runtime sealing keys or admin hashes.
func LoadMigrateConfig(path string) (DatabaseConfig, error) {
	var cfg Config
	if err := decodeConfig(path, &cfg); err != nil {
		return DatabaseConfig{}, err
	}
	if err := cfg.Database.validateMigrate(); err != nil {
		return DatabaseConfig{}, fmt.Errorf("config %s: %w", configLabel(path), err)
	}
	return cfg.Database, nil
}

// LoadRuntimeDBConfig loads only database.url for `archie bootstrap`.
func LoadRuntimeDBConfig(path string) (string, error) {
	var cfg Config
	if err := decodeConfig(path, &cfg); err != nil {
		return "", err
	}
	if cfg.Database.URL == "" {
		return "", fmt.Errorf("config %s: database.url is required", configLabel(path))
	}
	return cfg.Database.URL, nil
}

func decodeConfig(path string, cfg *Config) error {
	if path != "" {
		if _, err := toml.DecodeFile(path, cfg); err != nil {
			return fmt.Errorf("read config %s: %w", path, err)
		}
	}
	if err := applyEnv(cfg); err != nil {
		return fmt.Errorf("config %s: %w", configLabel(path), err)
	}
	return nil
}

func applyEnv(cfg *Config) error {
	overrides := []struct {
		envKey  string
		fileKey string
		target  *string
	}{
		{envKey: "ARCHIE_LISTEN", target: &cfg.Listen},
		{envKey: "ARCHIE_METRICS_LISTEN", target: &cfg.MetricsListen},
		{envKey: "ARCHIE_STATE_DIR", target: &cfg.StateDir},
		{envKey: "ARCHIE_DATABASE_URL", fileKey: "ARCHIE_DATABASE_URL_FILE", target: &cfg.Database.URL},
		{envKey: "ARCHIE_DATABASE_OWNER_URL", fileKey: "ARCHIE_DATABASE_OWNER_URL_FILE", target: &cfg.Database.OwnerURL},
		{envKey: "ARCHIE_AGE_IDENTITY", fileKey: "ARCHIE_AGE_IDENTITY_FILE", target: &cfg.AgeIdentity},
		{envKey: "ARCHIE_ADMIN_TOKEN_SHA256", fileKey: "ARCHIE_ADMIN_TOKEN_SHA256_FILE", target: &cfg.AdminTokenSHA256},
		{envKey: "ARCHIE_SHUTDOWN_GRACE", target: &cfg.ShutdownGraceRaw},
		{envKey: "ARCHIE_CATALOGUE_LOCATION", target: &cfg.Catalogue.Location},
		{envKey: "ARCHIE_CATALOGUE_PUBLIC_KEY", target: &cfg.Catalogue.PublicKey},
		{envKey: "ARCHIE_CATALOGUE_USERNAME", target: &cfg.Catalogue.Username},
		{envKey: "ARCHIE_CATALOGUE_PASSWORD", fileKey: "ARCHIE_CATALOGUE_PASSWORD_FILE", target: &cfg.Catalogue.Password},
		{envKey: "ARCHIE_CATALOGUE_AUTH_FILE", target: &cfg.Catalogue.AuthFile},
		{envKey: "AGE_FILE", target: &cfg.SecretEngines.Age.File},
		{envKey: "AGE_IDENTITY", target: &cfg.SecretEngines.Age.IdentityFile},
		{envKey: "ARCHIE_SANDBOX_AGENT_IMAGE", target: &cfg.Sandbox.AgentImage},
		{envKey: "ARCHIE_SANDBOX_SCRIPT_IMAGE", target: &cfg.Sandbox.ScriptImage},
		{envKey: "ARCHIE_SANDBOX_SERVICES_HOST", target: &cfg.Sandbox.ServicesHost},
		{envKey: "ARCHIE_SANDBOX_MAX_LIFETIME", target: &cfg.Sandbox.MaxLifetimeRaw},
		{envKey: "ARCHIE_OPENSHELL_ADDRESS", target: &cfg.Sandbox.OpenShell.Address},
		{envKey: "ARCHIE_OPENSHELL_WORKSPACE", target: &cfg.Sandbox.OpenShell.Workspace},
		{envKey: "ARCHIE_OPENSHELL_INSTANCE", target: &cfg.Sandbox.OpenShell.Instance},
		{envKey: "ARCHIE_OPENSHELL_TOKEN_CREDENTIAL", target: &cfg.Sandbox.OpenShell.TokenCredential},
		{envKey: "ARCHIE_OPENSHELL_TOKEN", fileKey: "ARCHIE_OPENSHELL_TOKEN_FILE", target: &cfg.Sandbox.OpenShell.Token},
		{envKey: "ARCHIE_OPENSHELL_CA_FILE", target: &cfg.Sandbox.OpenShell.CAFile},
		{envKey: "ARCHIE_OPENSHELL_CERT_FILE", target: &cfg.Sandbox.OpenShell.CertFile},
		{envKey: "ARCHIE_OPENSHELL_KEY_FILE", target: &cfg.Sandbox.OpenShell.KeyFile},
	}
	for _, o := range overrides {
		val, ok, err := envOrFile(o.envKey, o.fileKey)
		if err != nil {
			return err
		}
		if ok {
			*o.target = val
		}
	}
	for _, b := range []struct {
		envKey string
		target *bool
	}{
		{envKey: "ARCHIE_CATALOGUE_DISABLE_AUTO_UPDATE", target: &cfg.Catalogue.DisableAutoUpdate},
	} {
		if raw := strings.TrimSpace(os.Getenv(b.envKey)); raw != "" {
			v, err := strconv.ParseBool(raw)
			if err != nil {
				return fmt.Errorf("parse %s: %w", b.envKey, err)
			}
			*b.target = v
		}
	}
	return nil
}

func envOrFile(envKey, fileKey string) (string, bool, error) {
	val, hasEnv := os.LookupEnv(envKey)
	val = strings.TrimSpace(val)
	var filePath string
	var hasFile bool
	if fileKey != "" {
		filePath, hasFile = os.LookupEnv(fileKey)
		filePath = strings.TrimSpace(filePath)
	}
	if hasEnv && val != "" && hasFile && filePath != "" {
		return "", false, fmt.Errorf("set either %s or %s, not both", envKey, fileKey)
	}
	if hasFile && filePath != "" {
		raw, err := os.ReadFile(filePath) //nolint:gosec // operator-configured *_FILE secret path
		if err != nil {
			return "", false, fmt.Errorf("read %s (%s): %w", fileKey, filePath, err)
		}
		return strings.TrimSpace(string(raw)), true, nil
	}
	if hasEnv && val != "" {
		return val, true, nil
	}
	return "", false, nil
}

func configLabel(path string) string {
	if path == "" {
		return "env"
	}
	return path
}

func (c Config) validate() error {
	var errs []error
	if c.Listen == "" {
		errs = append(errs, errors.New("listen is empty"))
	}
	if c.Database.URL == "" {
		errs = append(errs, errors.New("database.url is required"))
	}
	// OwnerURL is optional in serving mode (migrations run out-of-band via
	// `archie migrate`). When set, it must still name a distinct DDL role.
	if c.Database.URL != "" && c.Database.OwnerURL != "" && c.Database.URL == c.Database.OwnerURL {
		errs = append(errs, errors.New("database.url and database.owner_url must name different roles"))
	}
	if c.AgeIdentity == "" {
		errs = append(errs, errors.New("age_identity is required"))
	}
	if !adminHash.MatchString(c.AdminTokenSHA256) {
		errs = append(errs, errors.New("admin_token_sha256 must be a hex SHA-256"))
	}
	if (c.Catalogue.Location == "") != (c.Catalogue.PublicKey == "") {
		errs = append(errs, errors.New("catalogue.location and catalogue.public_key must be set together"))
	}
	if (c.Catalogue.Username != "") != (c.Catalogue.Password != "") {
		errs = append(errs, errors.New("catalogue.username and catalogue.password must be set together"))
	}
	if (c.Sandbox.OpenShell.CertFile != "") != (c.Sandbox.OpenShell.KeyFile != "") {
		errs = append(errs, errors.New("sandbox.openshell.cert_file and sandbox.openshell.key_file must be set together"))
	}
	if (c.SecretEngines.Age.File == "") != (c.SecretEngines.Age.IdentityFile == "") {
		errs = append(errs, errors.New("secret_engines.age.file and secret_engines.age.identity_file must be set together"))
	}
	return errors.Join(errs...)
}

func (d DatabaseConfig) validateMigrate() error {
	var errs []error
	if d.URL == "" {
		errs = append(errs, errors.New("database.url is required"))
	}
	if d.OwnerURL == "" {
		errs = append(errs, errors.New("database.owner_url is required"))
	}
	if d.URL != "" && d.OwnerURL != "" && d.URL == d.OwnerURL {
		errs = append(errs, errors.New("database.url and database.owner_url must name different roles"))
	}
	return errors.Join(errs...)
}
