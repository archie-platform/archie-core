package archie

import (
	"context"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors"
)

// fakeExtensions is a target instance's packages and versions, with the same
// rules the real store applies: a default is one version per package.
type fakeExtensions struct {
	versions []connectors.PackageVersion
}

func (f *fakeExtensions) Versions(context.Context) ([]connectors.PackageVersion, error) {
	return f.versions, nil
}

func (f *fakeExtensions) SetDefaultVersions(_ context.Context, want []connectors.PackageVersion) error {
	for _, w := range want {
		for i := range f.versions {
			if f.versions[i].Name != w.Name {
				continue
			}
			f.versions[i].Default = f.versions[i].Version == w.Version
		}
	}
	return nil
}

func (f *fakeExtensions) defaults() map[string]string {
	out := map[string]string{}
	for _, v := range f.versions {
		if v.Default {
			out[v.Name] = v.Version
		}
	}
	return out
}

const extensionsBundleYAML = `schema_version: archie.bundle/v2
extensions:
  - name: github
    version: 2.0.0
    digest: sha256:2222
  - name: slack
    version: 1.0.0
    digest: sha256:aaaa
`

// TestApplyRefusesVersionsItCannotRun guards that a bundle recording a version
// the target hasn't accepted, or a digest that differs, is refused with every
// offender named and no package default moved.
func TestApplyRefusesVersionsItCannotRun(t *testing.T) {
	tests := []struct {
		name string
		held []connectors.PackageVersion
		want string
	}{
		{
			name: "version not accepted",
			held: []connectors.PackageVersion{
				{Name: "github", Version: "2.0.0", Digest: "sha256:2222", Accepted: false},
				{Name: "slack", Version: "1.0.0", Digest: "sha256:aaaa", Accepted: true, Default: true},
			},
			want: "github 2.0.0 is not accepted here",
		},
		{
			name: "digest differs",
			held: []connectors.PackageVersion{
				{Name: "github", Version: "2.0.0", Digest: "sha256:9999", Accepted: true},
				{Name: "slack", Version: "1.0.0", Digest: "sha256:aaaa", Accepted: true, Default: true},
			},
			want: "github 2.0.0 is sha256:9999 here",
		},
		{
			name: "package not installed",
			held: []connectors.PackageVersion{
				{Name: "slack", Version: "1.0.0", Digest: "sha256:aaaa", Accepted: true, Default: true},
			},
			want: "github 2.0.0 is not installed here",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target := &fakeExtensions{versions: tc.held}
			before := target.defaults()
			bundle, err := ParseBundle(t.Context(), []byte(extensionsBundleYAML))
			if err != nil {
				t.Fatalf("parse bundle: %v", err)
			}

			err = applyExtensions(t.Context(), target, bundle.Extensions, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected a refusal naming %q, got %v", tc.want, err)
			}
			if got := target.defaults(); len(got) != len(before) || got["github"] != before["github"] || got["slack"] != before["slack"] {
				t.Fatalf("a refusal changed the defaults: before %v, after %v", before, got)
			}
		})
	}
}

// TestApplyMovesPackageDefaults guards that a bundle whose recorded versions the
// target accepts moves each package's default to the recorded version, and that
// a dry run reports it without moving anything.
func TestApplyMovesPackageDefaults(t *testing.T) {
	tests := []struct {
		name   string
		dryRun bool
		want   string
	}{
		{name: "apply", want: "2.0.0"},
		{name: "dry run", dryRun: true, want: "1.0.0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target := &fakeExtensions{versions: []connectors.PackageVersion{
				{Name: "github", Version: "1.0.0", Digest: "sha256:1111", Accepted: true, Default: true},
				{Name: "github", Version: "2.0.0", Digest: "sha256:2222", Accepted: true},
				{Name: "slack", Version: "1.0.0", Digest: "sha256:aaaa", Accepted: true, Default: true},
			}}
			bundle, err := ParseBundle(t.Context(), []byte(extensionsBundleYAML))
			if err != nil {
				t.Fatalf("parse bundle: %v", err)
			}

			if err := applyExtensions(t.Context(), target, bundle.Extensions, tc.dryRun); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if got := target.defaults()["github"]; got != tc.want {
				t.Fatalf("github default is %s, want %s", got, tc.want)
			}
			if got := target.defaults()["slack"]; got != "1.0.0" {
				t.Fatalf("slack default is %s, want the unchanged 1.0.0", got)
			}
		})
	}
}
