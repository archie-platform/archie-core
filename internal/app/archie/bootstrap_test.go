package archie

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadBootstrapSpecAndEnvFiles guards headless bootstrap spec validation
// and *_FILE password injection.
func TestLoadBootstrapSpecAndEnvFiles(t *testing.T) {
	dir := t.TempDir()
	specPath := filepath.Join(dir, "bootstrap.toml")
	pwFile := filepath.Join(dir, "owner_pw")

	const testPW = "correct-horse-battery-staple-99" //nolint:gosec // test fixture password for bootstrap validation
	if err := os.WriteFile(pwFile, []byte(testPW+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	specTOML := `
public_url = "https://archie.staging.example.com"
trusted_proxies = ["10.0.0.0/8"]

[owner]
email = "ops-admin@example.com"
display_name = "Platform Owner"

[oidc]
issuer = "https://idp.example.com"
audience = "archie-staging"
client_id = "archie-web"
`
	if err := os.WriteFile(specPath, []byte(specTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ARCHIE_BOOTSTRAP_OWNER_PASSWORD_FILE", pwFile)
	spec, err := LoadBootstrapSpec(specPath)
	if err != nil {
		t.Fatalf("LoadBootstrapSpec: %v", err)
	}
	if spec.Owner.Password != testPW {
		t.Fatalf("Password mismatch")
	}
	if spec.OIDC.ClientID != "archie-web" || spec.PublicURL != "https://archie.staging.example.com" {
		t.Fatalf("unexpected spec: %+v", spec)
	}

	// Setting both password env and file must fail loudly.
	t.Setenv("ARCHIE_BOOTSTRAP_OWNER_PASSWORD", testPW)
	if _, err := LoadBootstrapSpec(specPath); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}
}

func TestLoadBootstrapSpecRejectsInvalidFields(t *testing.T) {
	t.Setenv("ARCHIE_BOOTSTRAP_PUBLIC_URL", "not-a-url")
	t.Setenv("ARCHIE_BOOTSTRAP_OWNER_EMAIL", "admin@example.com")
	t.Setenv("ARCHIE_BOOTSTRAP_OWNER_DISPLAY_NAME", "Owner")
	t.Setenv("ARCHIE_BOOTSTRAP_OWNER_PASSWORD", "correct-horse-battery-staple-99")
	if _, err := LoadBootstrapSpec(""); err == nil {
		t.Fatal("expected invalid public_url error")
	}

	t.Setenv("ARCHIE_BOOTSTRAP_PUBLIC_URL", "https://archie.example.com")
	t.Setenv("ARCHIE_BOOTSTRAP_OIDC_ISSUER", "https://idp.example.com")
	if _, err := LoadBootstrapSpec(""); err == nil {
		t.Fatal("expected unpaired OIDC fields error")
	}
}
