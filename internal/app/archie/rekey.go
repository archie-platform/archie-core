package archie

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"filippo.io/age"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
	"github.com/archie-platform/archie-core/internal/platform/pg"
	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events"
	"github.com/archie-platform/archie-core/modules/governance"
)

const rekeyLockKey = "archie.rekey.owner"

// RekeyConfig holds the old and new age identities and optional backup
// recipients used by `archie rekey`.
type RekeyConfig struct {
	OldIdentity string
	NewIdentity string
	NewBackups  []string
}

// LoadRekeyConfig resolves old and new age identities from flags or
// ARCHIE_OLD_AGE_IDENTITY[_FILE] and ARCHIE_NEW_AGE_IDENTITY[_FILE], and
// validates that both are non-empty, valid, and distinct.
func LoadRekeyConfig(oldIdentity, newIdentity string, newBackups []string) (RekeyConfig, error) {
	oldVal := strings.TrimSpace(oldIdentity)
	if envOld, ok, err := envOrFile("ARCHIE_OLD_AGE_IDENTITY", "ARCHIE_OLD_AGE_IDENTITY_FILE"); err != nil {
		return RekeyConfig{}, err
	} else if ok {
		oldVal = envOld
	}

	newVal := strings.TrimSpace(newIdentity)
	if envNew, ok, err := envOrFile("ARCHIE_NEW_AGE_IDENTITY", "ARCHIE_NEW_AGE_IDENTITY_FILE"); err != nil {
		return RekeyConfig{}, err
	} else if ok {
		newVal = envNew
	}

	backups := make([]string, len(newBackups))
	for i, b := range newBackups {
		backups[i] = strings.TrimSpace(b)
	}

	rcfg := RekeyConfig{
		OldIdentity: oldVal,
		NewIdentity: newVal,
		NewBackups:  backups,
	}
	if _, _, err := rcfg.sealers(); err != nil {
		return RekeyConfig{}, err
	}
	return rcfg, nil
}

func (c RekeyConfig) sealers() (oldSealer, newSealer *seal.Sealer, err error) {
	if c.OldIdentity == "" {
		return nil, nil, errors.New("old age identity is required")
	}
	if c.NewIdentity == "" {
		return nil, nil, errors.New("new age identity is required")
	}
	oldID, err := age.ParseX25519Identity(c.OldIdentity)
	if err != nil {
		return nil, nil, fmt.Errorf("old age identity: %w", err)
	}
	newID, err := age.ParseX25519Identity(c.NewIdentity)
	if err != nil {
		return nil, nil, fmt.Errorf("new age identity: %w", err)
	}
	if oldID.String() == newID.String() {
		return nil, nil, errors.New("old and new age identities must be distinct")
	}
	oldSealer, err = seal.New(oldID.String(), nil)
	if err != nil {
		return nil, nil, fmt.Errorf("old sealer: %w", err)
	}
	newSealer, err = seal.New(newID.String(), c.NewBackups)
	if err != nil {
		return nil, nil, fmt.Errorf("new sealer: %w", err)
	}
	return oldSealer, newSealer, nil
}

// Rekey rotates age sealing identities atomically across connectors credentials
// and event HMAC secrets under a Postgres advisory lock.
func Rekey(ctx context.Context, configPath string, rcfg RekeyConfig) error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "archie", "version", buildinfo.Version)
	oldSealer, newSealer, err := rcfg.sealers()
	if err != nil {
		return err
	}
	dbURL, err := LoadRuntimeDBConfig(configPath)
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
	release, err := lockRekey(ctx, db)
	if err != nil {
		return err
	}
	defer release()

	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin rekey transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	creds, err := connectors.RekeyCredentials(ctx, tx, oldSealer, newSealer)
	if err != nil {
		return err
	}
	sources, err := events.RekeySources(ctx, tx, oldSealer, newSealer)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit rekey transaction: %w", err)
	}
	audit.Emit(ctx, audit.NewModule(db, log, orgID), log, audit.Event{
		Category:     "crypto",
		Action:       "sealing.rekey",
		ActorID:      string(governance.SystemID),
		ActorKind:    "system",
		ResourceKind: "org",
		ResourceID:   orgID,
		Outcome:      "success",
		Detail: map[string]any{
			"credentials_rekeyed": creds,
			"sources_rekeyed":     sources,
			"backup_recipients":   len(rcfg.NewBackups),
		},
	})
	log.InfoContext(ctx, "age sealing keys rotated",
		"credentials_rekeyed", creds,
		"sources_rekeyed", sources,
		"backup_recipients", len(rcfg.NewBackups),
	)
	return nil
}

func lockRekey(ctx context.Context, db *sqlx.DB) (func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("lock rekey: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", rekeyLockKey); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("lock rekey: %w", err)
	}
	return func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx),
			"SELECT pg_advisory_unlock(hashtextextended($1, 0))", rekeyLockKey)
		_ = conn.Close()
	}, nil
}
