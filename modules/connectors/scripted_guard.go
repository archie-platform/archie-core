package connectors

import (
	"context"
	"fmt"

	"google.golang.org/grpc"

	gpb "github.com/archie-platform/archie-core/internal/contracts/guard/v1"
	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// scriptedGuardClient serves a guard package as the guard client the go-plugin
// host serves, so judgement calls a package guard through the same Guard it
// calls an extension guard through.
type scriptedGuardClient struct {
	scripted *scriptedClient
	pkg      *pkghost.Package
}

var _ gpb.GuardServiceClient = (*scriptedGuardClient)(nil)

func (c *scriptedGuardClient) Configure(context.Context, *gpb.ConfigureRequest, ...grpc.CallOption) (*gpb.ConfigureResponse, error) {
	return &gpb.ConfigureResponse{}, nil
}

func (c *scriptedGuardClient) Describe(context.Context, *gpb.DescribeRequest, ...grpc.CallOption) (*gpb.DescribeResponse, error) {
	m := c.scripted.man
	return &gpb.DescribeResponse{Contract: contractVersion, Name: m.Name, Version: m.Version, Advisory: m.Capabilities.Advisory}, nil
}

func (c *scriptedGuardClient) Judge(ctx context.Context, in *gpb.JudgeRequest, _ ...grpc.CallOption) (*gpb.JudgeResponse, error) {
	a := pkghost.Action{
		Operation: in.GetName(), Input: in.GetInput(), Digest: in.GetDigest(), Diagnosis: in.GetDiagnosis(),
		Target: pkghost.Target{Kind: in.GetTarget().GetKind(), ID: in.GetTarget().GetId(), Environment: in.GetTarget().GetEnvironment(), Disposable: in.GetTarget().GetDisposable()},
		Effect: pkghost.Effect{
			ReadOnly: in.GetEffect().GetReadOnly(), Summary: in.GetEffect().GetSummary(),
			Reversibility: reversibilityName(in.GetEffect().GetReversibility()),
		},
	}
	for _, e := range in.GetEvidence() {
		a.Evidence = append(a.Evidence, pkghost.Evidence{Source: e.GetSource(), Text: e.GetText()})
	}
	v, err := c.pkg.Judge(ctx, a)
	if err != nil {
		return nil, scriptedStatus(err)
	}
	out := &gpb.JudgeResponse{Ceiling: gpb.Ceiling(v.Ceiling), BlindSpots: v.BlindSpots}
	for _, f := range v.Findings {
		out.Findings = append(out.Findings, &gpb.Finding{Text: f.Text, Evidence: f.Evidence, Strength: strengthOf(f.Strength)})
	}
	return out, nil
}

func reversibilityName(r gpb.Reversibility) string {
	switch r {
	case gpb.Reversibility_REVERSIBILITY_UNDONE_AUTOMATICALLY:
		return pkghost.UndoneAutomatically
	case gpb.Reversibility_REVERSIBILITY_RECOVERABLE:
		return pkghost.Recoverable
	case gpb.Reversibility_REVERSIBILITY_IRREVERSIBLE:
		return pkghost.Irreversible
	}
	return ""
}

func strengthOf(s string) gpb.Strength {
	switch s {
	case "weak":
		return gpb.Strength_STRENGTH_WEAK
	case "moderate":
		return gpb.Strength_STRENGTH_MODERATE
	case "strong":
		return gpb.Strength_STRENGTH_STRONG
	}
	return gpb.Strength_STRENGTH_UNSPECIFIED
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
		settings = append(settings, Setting{Key: s.Key, Label: s.Label, Description: s.Description, Secret: s.Secret, Required: s.Required, Type: guardSettingType(s.Type), Options: s.Options})
	}
	if err := validateSettingsSchema(settings); err != nil {
		return nil, fmt.Errorf("guard %q: %w", a.PackageName, err)
	}
	g := NewGuard(a.PackageName, man.Version, a.SHA256, man.Capabilities.Advisory, spec.Settings, settings, &scriptedGuardClient{scripted: client, pkg: client.pkg})
	return g, nil
}

func guardSettingType(t string) string {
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
