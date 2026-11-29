package archie

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
	"github.com/archie-platform/archie-core/internal/platform/pg"
	"github.com/archie-platform/archie-core/modules/governance"
)

// BootstrapSpec defines headless first-boot provisioning for automated stage
// rollouts, avoiding exposing an unauthenticated setup page.
type BootstrapSpec struct {
	PublicURL      string             `toml:"public_url"`
	TrustedProxies []string           `toml:"trusted_proxies"`
	Owner          BootstrapOwnerSpec `toml:"owner"`
	OIDC           BootstrapOIDCSpec  `toml:"oidc"`
}

// BootstrapOwnerSpec creates the initial instance owner when none exists yet.
type BootstrapOwnerSpec struct {
	Email       string `toml:"email"`
	DisplayName string `toml:"display_name"`
	Password    string `toml:"password"`
}

// BootstrapOIDCSpec configures corporate SSO at bootstrap time.
type BootstrapOIDCSpec struct {
	Issuer   string `toml:"issuer"`
	Audience string `toml:"audience"`
	ClientID string `toml:"client_id"`
}

// LoadBootstrapSpec reads specPath (when non-empty) and applies
// ARCHIE_BOOTSTRAP_* and *_FILE environment overrides.
func LoadBootstrapSpec(specPath string) (BootstrapSpec, error) {
	var spec BootstrapSpec
	if specPath != "" {
		if _, err := toml.DecodeFile(specPath, &spec); err != nil {
			return BootstrapSpec{}, fmt.Errorf("read bootstrap spec %s: %w", specPath, err)
		}
	}
	if err := applyBootstrapEnv(&spec); err != nil {
		return BootstrapSpec{}, err
	}
	if err := spec.validate(); err != nil {
		return BootstrapSpec{}, fmt.Errorf("bootstrap spec: %w", err)
	}
	return spec, nil
}

func applyBootstrapEnv(spec *BootstrapSpec) error {
	overrides := []struct {
		envKey  string
		fileKey string
		target  *string
	}{
		{envKey: "ARCHIE_BOOTSTRAP_PUBLIC_URL", target: &spec.PublicURL},
		{envKey: "ARCHIE_BOOTSTRAP_OWNER_EMAIL", target: &spec.Owner.Email},
		{envKey: "ARCHIE_BOOTSTRAP_OWNER_DISPLAY_NAME", target: &spec.Owner.DisplayName},
		{envKey: "ARCHIE_BOOTSTRAP_OWNER_PASSWORD", fileKey: "ARCHIE_BOOTSTRAP_OWNER_PASSWORD_FILE", target: &spec.Owner.Password},
		{envKey: "ARCHIE_BOOTSTRAP_OIDC_ISSUER", target: &spec.OIDC.Issuer},
		{envKey: "ARCHIE_BOOTSTRAP_OIDC_AUDIENCE", target: &spec.OIDC.Audience},
		{envKey: "ARCHIE_BOOTSTRAP_OIDC_CLIENT_ID", target: &spec.OIDC.ClientID},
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
	return nil
}

func (s BootstrapSpec) validate() error {
	auth := governance.AuthenticationSettings{
		PublicURL:      strings.TrimRight(strings.TrimSpace(s.PublicURL), "/"),
		OIDCIssuer:     strings.TrimSpace(s.OIDC.Issuer),
		OIDCAudience:   strings.TrimSpace(s.OIDC.Audience),
		OIDCClientID:   strings.TrimSpace(s.OIDC.ClientID),
		TrustedProxies: s.TrustedProxies,
	}
	if err := auth.Validate(); err != nil {
		return err
	}
	reg := governance.AccountRegistration{
		PublicURL:   auth.PublicURL,
		Email:       strings.TrimSpace(s.Owner.Email),
		DisplayName: strings.TrimSpace(s.Owner.DisplayName),
		Password:    s.Owner.Password,
	}
	return reg.Validate()
}

// Bootstrap idempotently provisions the initial owner account, shipped org
// policies, and OIDC/proxy settings using only the runtime database role.
func Bootstrap(ctx context.Context, configPath, specPath string) error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "archie", "version", buildinfo.Version)
	dbURL, err := LoadRuntimeDBConfig(configPath)
	if err != nil {
		return err
	}
	spec, err := LoadBootstrapSpec(specPath)
	if err != nil {
		return err
	}
	db, err := pg.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if err := pg.VerifySchema(ctx, db); err != nil {
		return err
	}

	settings := governance.NewModule(db, log.With("module", "governance"), orgID)
	required, err := settings.AccountSetupRequired(ctx)
	if err != nil {
		return fmt.Errorf("check setup state: %w", err)
	}
	if required {
		if _, err := settings.RegisterAccount(ctx, governance.AccountRegistration{
			PublicURL:   strings.TrimRight(strings.TrimSpace(spec.PublicURL), "/"),
			Email:       strings.TrimSpace(spec.Owner.Email),
			DisplayName: strings.TrimSpace(spec.Owner.DisplayName),
			Password:    spec.Owner.Password,
		}, true); err != nil && !errors.Is(err, governance.ErrInvalidIdentity) {
			return fmt.Errorf("register bootstrap owner: %w", err)
		}
		log.InfoContext(ctx, "bootstrapped initial owner")
	} else {
		log.InfoContext(ctx, "owner setup already complete; skipping owner creation")
	}
	if err := settings.EnsureShippedOrgPolicies(ctx, governance.DefaultOrgID); err != nil {
		return fmt.Errorf("seed role policies: %w", err)
	}
	if spec.OIDC.Issuer != "" || len(spec.TrustedProxies) > 0 {
		adminCtx := governance.WithPrincipal(ctx, governance.Principal{
			IdentityID: governance.SystemID,
			Kind:       governance.KindSystem,
			Org:        governance.DefaultOrgID,
			Memberships: []governance.Membership{{
				IdentityID: governance.SystemID,
				OrgID:      governance.DefaultOrgID,
				Role:       governance.RoleOwner,
			}},
		})
		if err := settings.SaveAuthenticationSettings(adminCtx, governance.AuthenticationSettings{
			PublicURL:      strings.TrimRight(strings.TrimSpace(spec.PublicURL), "/"),
			OIDCIssuer:     strings.TrimSpace(spec.OIDC.Issuer),
			OIDCAudience:   strings.TrimSpace(spec.OIDC.Audience),
			OIDCClientID:   strings.TrimSpace(spec.OIDC.ClientID),
			TrustedProxies: spec.TrustedProxies,
		}); err != nil {
			return fmt.Errorf("save authentication settings: %w", err)
		}
		log.InfoContext(ctx, "applied bootstrap authentication settings")
	}
	return nil
}
