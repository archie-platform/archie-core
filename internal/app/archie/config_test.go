package archie

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
)

// TestLoadConfigRuntimeAndEnvFiles guards containerised secret injection and
// DML-only serving mode where owner_url is omitted from the runtime pod.
func TestLoadConfigRuntimeAndEnvFiles(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	const adminSHA = "4444444444444444444444444444444444444444444444444444444444444444"
	const wantDBURL = "postgres://archie_app:pass@db:5432/archie?sslmode=verify-full" //nolint:gosec // test fixture DSN without real credentials
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "db_url")
	ageFile := filepath.Join(dir, "age_key")
	stateDir := filepath.Join(dir, "state")

	if err := os.WriteFile(dbFile, []byte(wantDBURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ageFile, []byte(id.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ARCHIE_LISTEN", "0.0.0.0:8080")
	t.Setenv("ARCHIE_STATE_DIR", stateDir)
	t.Setenv("ARCHIE_DATABASE_URL_FILE", dbFile)
	t.Setenv("ARCHIE_AGE_IDENTITY_FILE", ageFile)
	t.Setenv("ARCHIE_ADMIN_TOKEN_SHA256", adminSHA)
	t.Setenv("ARCHIE_SHUTDOWN_GRACE", "45s")

	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig from env: %v", err)
	}
	if cfg.Database.OwnerURL != "" {
		t.Fatalf("OwnerURL = %q, want empty in runtime-only mode", cfg.Database.OwnerURL)
	}
	if cfg.Database.URL != wantDBURL {
		t.Fatalf("Database.URL = %q", cfg.Database.URL)
	}
	if cfg.ShutdownGrace != 45*time.Second {
		t.Fatalf("ShutdownGrace = %s, want 45s", cfg.ShutdownGrace)
	}

	// Setting both ENV and ENV_FILE must fail loudly rather than picking one silently.
	t.Setenv("ARCHIE_DATABASE_URL", "postgres://other@db:5432/archie")
	if _, err := LoadConfig(""); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}

	t.Run("catalogue auth env and file overrides", func(t *testing.T) {
		passFile := filepath.Join(dir, "registry_pass")
		authFile := filepath.Join(dir, "config.json")
		if err := os.WriteFile(passFile, []byte("oci-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(authFile, []byte(`{"auths":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ARCHIE_DATABASE_URL", "")
		t.Setenv("ARCHIE_CATALOGUE_USERNAME", "oci-bot")
		t.Setenv("ARCHIE_CATALOGUE_PASSWORD_FILE", passFile)
		t.Setenv("ARCHIE_CATALOGUE_AUTH_FILE", authFile)

		got, err := LoadConfig("")
		if err != nil {
			t.Fatalf("LoadConfig with catalogue auth: %v", err)
		}
		if got.Catalogue.Username != "oci-bot" || got.Catalogue.Password != "oci-secret" || got.Catalogue.AuthFile != authFile {
			t.Fatalf("unexpected catalogue auth config: %+v", got.Catalogue)
		}

		t.Setenv("ARCHIE_CATALOGUE_PASSWORD", "")
		t.Setenv("ARCHIE_CATALOGUE_PASSWORD_FILE", "")
		if _, err := LoadConfig(""); err == nil || !strings.Contains(err.Error(), "must be set together") {
			t.Fatalf("expected paired registry credential error, got %v", err)
		}
	})
}

// TestLoadMigrateConfigRequiresOnlyDatabaseRoles guards migration jobs running
// without runtime sealing keys or bootstrap admin hashes.
func TestLoadMigrateConfigRequiresOnlyDatabaseRoles(t *testing.T) {
	t.Setenv("ARCHIE_DATABASE_URL", "postgres://archie_app:pass@db:5432/archie")
	t.Setenv("ARCHIE_DATABASE_OWNER_URL", "postgres://archie_owner:pass@db:5432/archie")

	dbCfg, err := LoadMigrateConfig("")
	if err != nil {
		t.Fatalf("LoadMigrateConfig: %v", err)
	}
	if dbCfg.OwnerURL == "" || dbCfg.URL == "" {
		t.Fatalf("unexpected empty DB config: %+v", dbCfg)
	}

	t.Setenv("ARCHIE_DATABASE_OWNER_URL", dbCfg.URL)
	if _, err := LoadMigrateConfig(""); err == nil {
		t.Fatal("expected error when owner_url matches url")
	}
}

// TestLoadConfigCatalogueAndSecretEngines guards air-gapped catalogue
// overrides and the age secret engine's file and identity.
func TestLoadConfigCatalogueAndSecretEngines(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	const adminSHA = "5555555555555555555555555555555555555555555555555555555555555555"
	const dsn = "postgres://archie_app:pass@db:5432/archie" //nolint:gosec // test fixture DSN without real credentials
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	tomlBody := `
listen = "0.0.0.0:8080"
admin_token_sha256 = "` + adminSHA + `"
age_identity = "` + id.String() + `"
state_dir = "` + filepath.Join(dir, "state") + `"

[database]
url = "` + dsn + `"

[catalogue]
location = "oci://registry.internal/archie/catalogue"
public_key = "PLouShOzvRqy1QbYaJplaM41/ulgKFN8ZQ7g1rI02Fc="
disable_auto_update = true

[secret_engines.age]
file = "/state/age/secrets.age"
identity_file = "/state/age/identity.txt"
`
	if err := os.WriteFile(path, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Catalogue.DisableAutoUpdate || cfg.Catalogue.Location != "oci://registry.internal/archie/catalogue" {
		t.Fatalf("unexpected catalogue config: %+v", cfg.Catalogue)
	}
	if age := cfg.SecretEngines.Age; age.File != "/state/age/secrets.age" || age.IdentityFile != "/state/age/identity.txt" {
		t.Fatalf("unexpected age engine config: %+v", age)
	}

	// The deployment names both paths in the environment, and half of the pair
	// is refused rather than read as a whole one.
	t.Setenv("AGE_FILE", "/state/age/secrets.age")
	t.Setenv("AGE_IDENTITY", "/state/age/identity.txt")
	envPath := filepath.Join(dir, "env.toml")
	if err := os.WriteFile(envPath, []byte(strings.SplitN(tomlBody, "[secret_engines.age]", 2)[0]), 0o600); err != nil {
		t.Fatal(err)
	}
	envCfg, err := LoadConfig(envPath)
	if err != nil {
		t.Fatalf("LoadConfig with the age paths in the environment: %v", err)
	}
	if envCfg.SecretEngines.Age.IdentityFile != "/state/age/identity.txt" {
		t.Fatalf("age identity from the environment = %q", envCfg.SecretEngines.Age.IdentityFile)
	}
	t.Setenv("AGE_IDENTITY", "")
	if _, err := LoadConfig(envPath); err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Fatalf("expected paired age engine error, got %v", err)
	}

	// Catalogue location without public_key must fail validation.
	t.Setenv("ARCHIE_CATALOGUE_PUBLIC_KEY", "")
	badPath := filepath.Join(dir, "bad.toml")
	badBody := strings.ReplaceAll(tomlBody, `public_key = "PLouShOzvRqy1QbYaJplaM41/ulgKFN8ZQ7g1rI02Fc="`, "")
	if err := os.WriteFile(badPath, []byte(badBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badPath); err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Fatalf("expected paired catalogue error, got %v", err)
	}
}

// TestLoadConfigSandboxOpenShell guards TOML, env, and *_FILE configuration for
// core's sandbox host, image authority, and sealed OpenShell gateway token.
func TestLoadConfigSandboxOpenShell(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	const adminSHA = "6666666666666666666666666666666666666666666666666666666666666666"
	const dsn = "postgres://archie_app:pass@db:5432/archie" //nolint:gosec // test fixture DSN without real credentials
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	tokenFile := filepath.Join(dir, "gateway-token")
	if err := os.WriteFile(tokenFile, []byte("fake-openshell-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tomlBody := `
listen = "0.0.0.0:8080"
admin_token_sha256 = "` + adminSHA + `"
age_identity = "` + id.String() + `"
state_dir = "` + filepath.Join(dir, "state") + `"

[database]
url = "` + dsn + `"

[sandbox]
agent_image = "ghcr.io/archie-platform/agent@sha256:1111111111111111111111111111111111111111111111111111111111111111"
script_image = "ghcr.io/archie-platform/script@sha256:2222222222222222222222222222222222222222222222222222222222222222"
services_host = "archie.archie-prod.svc"
max_lifetime = "45m"

[sandbox.openshell]
address = "archie-openshell-gateway:8080"
workspace = "archie-prod"
instance = "prod-01"
token_credential = "openshell-gateway"
ca_file = "/etc/archie/openshell-tls/ca.crt"
`
	if err := os.WriteFile(path, []byte(tomlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARCHIE_OPENSHELL_TOKEN_FILE", tokenFile)

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Sandbox.MaxLifetime != 45*time.Minute || cfg.Sandbox.ServicesHost != "archie.archie-prod.svc" {
		t.Fatalf("unexpected sandbox config: %+v", cfg.Sandbox)
	}
	if cfg.Sandbox.OpenShell.Address != "archie-openshell-gateway:8080" || cfg.Sandbox.OpenShell.Token != "fake-openshell-token" {
		t.Fatalf("unexpected openshell config: %+v", cfg.Sandbox.OpenShell)
	}
	cc := cfg.Sandbox.toConnectorsConfig()
	if cc.OpenShell == nil || cc.Authority.Agent == "" || cc.Authority.Script == "" {
		t.Fatalf("unexpected converted connectors SandboxConfig: %+v", cc)
	}

	t.Setenv("ARCHIE_OPENSHELL_CERT_FILE", "/etc/archie/openshell-tls/tls.crt")
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Fatalf("expected paired openshell client cert/key error, got %v", err)
	}
}
