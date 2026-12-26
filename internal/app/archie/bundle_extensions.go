package archie

import (
	"context"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/connectors"
)

// extensionVersions is the connectors API through which a bundle reads the
// package versions this stage holds and moves the version each package runs by
// default.
type extensionVersions interface {
	// Versions reports every version of every accepted package.
	Versions(ctx context.Context) ([]connectors.PackageVersion, error)
	// SetDefaultVersions points each named package's default at its version.
	SetDefaultVersions(ctx context.Context, want []connectors.PackageVersion) error
}

// txExtensions runs those calls on the transaction a bundle apply holds, so the
// default versions it moves commit with the rest of the apply.
type txExtensions struct {
	q sqlx.ExtContext
}

func (t txExtensions) Versions(ctx context.Context) ([]connectors.PackageVersion, error) {
	return connectors.Versions(ctx, t.q)
}

func (t txExtensions) SetDefaultVersions(ctx context.Context, want []connectors.PackageVersion) error {
	return connectors.SetDefaultVersions(ctx, t.q, want)
}

// errExtensionsRefused marks an update set whose recorded extension versions
// this instance can't run. The error lists every one.
var errExtensionsRefused = errors.New("the update set records extension versions this instance can't run")

// applyExtensions makes the instance run the versions a bundle records. It
// refuses everything the instance can't run before it moves any default, so a
// refusal changes nothing, and a dry run reports the same refusal without
// writing.
func applyExtensions(ctx context.Context, ext extensionVersions, want []BundlePackage, dryRun bool) error {
	held, err := ext.Versions(ctx)
	if err != nil {
		return err
	}
	if err := checkExtensions(held, want); err != nil {
		return err
	}
	if dryRun {
		return nil
	}
	set := make([]connectors.PackageVersion, len(want))
	for i, w := range want {
		set[i] = connectors.PackageVersion{Name: w.Name, Version: w.Version}
	}
	return ext.SetDefaultVersions(ctx, set)
}

// checkExtensions reports every version a bundle records that this instance
// can't run: a package or version it doesn't hold, a version whose grants it
// hasn't accepted, or a binary digest that differs from the recorded one.
func checkExtensions(held []connectors.PackageVersion, want []BundlePackage) error {
	known := make(map[[2]string]connectors.PackageVersion, len(held))
	for _, v := range held {
		known[[2]string{v.Name, v.Version}] = v
	}
	var problems []error
	for _, w := range want {
		v, ok := known[[2]string{w.Name, w.Version}]
		switch {
		case !ok:
			problems = append(problems, fmt.Errorf("%s %s is not installed here", w.Name, w.Version))
		case !v.Accepted:
			problems = append(problems, fmt.Errorf("%s %s is not accepted here", w.Name, w.Version))
		case normaliseDigest(v.Digest) != normaliseDigest(w.Digest):
			problems = append(problems, fmt.Errorf("%s %s is %s here, and the update set records %s", w.Name, w.Version, v.Digest, w.Digest))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%w:\n%w", errExtensionsRefused, errors.Join(problems...))
}

// movedPackages names the packages whose default version an apply moves, so the
// installations that follow them can be restarted on the new version.
func movedPackages(diff BundleDiff) []string {
	var out []string
	for _, c := range diff.Extensions {
		if c.Op != DiffRemove {
			out = append(out, c.Name)
		}
	}
	return out
}
