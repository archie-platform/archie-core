package connectors

import (
	"context"
	"fmt"

	"github.com/jmoiron/sqlx"
)

// PackageVersion is one version of one accepted package, as the instance holds
// it. Accepted says the instance accepted the grants it declares, and Default
// says the package runs it unless an installation pins another version.
type PackageVersion struct {
	Name     string
	Version  string
	Digest   string
	Accepted bool
	Default  bool
}

// Versions reads every version of every accepted package, in package and
// version order, so a promotion bundle can record what this instance runs and
// a later stage can refuse what it can't run.
func Versions(ctx context.Context, q sqlx.QueryerContext) ([]PackageVersion, error) {
	var rows []struct {
		Name     string `db:"package_name"`
		Version  string `db:"version"`
		Digest   string `db:"sha256"`
		Accepted bool   `db:"accepted"`
		Default  bool   `db:"is_default"`
	}
	if err := sqlx.SelectContext(ctx, q, &rows, `
		SELECT p.name AS package_name, v.version, v.sha256, v.accepted IS NOT NULL AS accepted,
		       v.id = p.default_version_id AS is_default
		FROM connectors.packages p
		JOIN connectors.package_versions v ON v.package_id = p.id
		ORDER BY p.name, v.version`); err != nil {
		return nil, fmt.Errorf("read package versions: %w", err)
	}
	out := make([]PackageVersion, 0, len(rows))
	for _, r := range rows {
		out = append(out, PackageVersion{
			Name: r.Name, Version: r.Version, Digest: r.Digest, Accepted: r.Accepted, Default: r.Default,
		})
	}
	return out, nil
}

// SetDefaultVersions points each package's default version at the version
// named by name and version; the rest of each entry is ignored. It moves a
// default only, so callers check that the instance accepts the version first,
// and it writes in the caller's transaction so the move commits with whatever
// else that transaction changed.
func SetDefaultVersions(ctx context.Context, tx sqlx.ExecerContext, want []PackageVersion) error {
	if len(want) == 0 {
		return nil
	}
	names := make([]string, len(want))
	versions := make([]string, len(want))
	for i, w := range want {
		names[i], versions[i] = w.Name, w.Version
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE connectors.packages p
		SET default_version_id = v.id, updated_at = now()
		FROM connectors.package_versions v, unnest($1::text[], $2::text[]) AS w (name, version)
		WHERE p.name = w.name AND v.package_id = p.id AND v.version = w.version
		  AND p.default_version_id IS DISTINCT FROM v.id`, names, versions); err != nil {
		return fmt.Errorf("set default versions: %w", err)
	}
	return nil
}
