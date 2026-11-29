package connectors

import (
	"context"
	"fmt"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// scriptedGuardClient serves a guard package to Guard.
type scriptedGuardClient struct {
	pkg *pkghost.Package
}

var _ GuardClient = (*scriptedGuardClient)(nil)

func (c *scriptedGuardClient) Judge(ctx context.Context, r GuardRequest) (GuardAnswer, error) {
	a := pkghost.Action{
		Operation: r.Name, Input: r.Input, Digest: r.Digest, Diagnosis: r.Diagnosis,
		Target: pkghost.Target{Kind: r.Target.Kind, ID: r.Target.ID, Environment: r.Target.Environment, Disposable: r.Target.Disposable},
		Effect: pkghost.Effect{
			ReadOnly: r.Effect.ReadOnly, Summary: r.Effect.Summary,
			Reversibility: reversibilityName(r.Effect.Reversibility),
		},
	}
	for _, e := range r.Evidence {
		a.Evidence = append(a.Evidence, pkghost.Evidence{Source: e.Source, Text: e.Text})
	}
	v, err := c.pkg.Judge(ctx, a)
	if err != nil {
		return GuardAnswer{}, err
	}
	out := GuardAnswer{Ceiling: v.Ceiling, BlindSpots: v.BlindSpots}
	for _, f := range v.Findings {
		out.Findings = append(out.Findings, GuardFinding{Text: f.Text, Evidence: f.Evidence, Strength: f.Strength})
	}
	return out, nil
}

func reversibilityName(r Reversibility) string {
	switch r {
	case UndoneAutomatically:
		return pkghost.UndoneAutomatically
	case Recoverable:
		return pkghost.Recoverable
	case Irreversible:
		return pkghost.Irreversible
	}
	return ""
}

// startScriptedGuard loads a guard package and returns it as the Guard
// judgement calls.
func (m *Module) startScriptedGuard(ctx context.Context, a store.Installed, spec Spec, source []byte, state pkghost.StateStore) (*Guard, error) {
	man, err := pkghost.ParseManifest(a.Manifest)
	if err != nil {
		return nil, err
	}
	client, err := m.newScriptedClient(ctx, a, man, source, spec, state)
	if err != nil {
		return nil, err
	}
	settings := make([]Setting, 0, len(man.Settings))
	for _, s := range man.Settings {
		settings = append(settings, Setting{Key: s.Key, Label: s.Label, Description: s.Description, Secret: s.Secret, Required: s.Required, Type: settingType(s.Type), Options: s.Options})
	}
	if err := validateSettingsSchema(settings); err != nil {
		return nil, fmt.Errorf("guard %q: %w", a.PackageName, err)
	}
	g := NewGuard(a.PackageName, man.Version, a.SHA256, man.Capabilities.Advisory, spec.Settings, settings, &scriptedGuardClient{pkg: client.pkg})
	return g, nil
}

func settingType(t string) string {
	switch t {
	case pkghost.SettingNumber:
		return SettingNumber
	case pkghost.SettingBoolean:
		return SettingBoolean
	case pkghost.SettingSelect:
		return SettingSelect
	}
	return SettingString
}
