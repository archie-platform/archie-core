package archie

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

func genAgeIdentity(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestLoadRekeyConfigValidationAndOverrides guards `archie rekey` key parsing,
// *_FILE secret loading, ambiguity refusal, and identical-key rejection.
func TestLoadRekeyConfigValidationAndOverrides(t *testing.T) {
	oldID := genAgeIdentity(t)
	newID := genAgeIdentity(t)
	backupID := genAgeIdentity(t)

	dir := t.TempDir()
	oldFile := filepath.Join(dir, "old_age_key")
	newFile := filepath.Join(dir, "new_age_key")
	if err := os.WriteFile(oldFile, []byte(oldID.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte(newID.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("flags", func(t *testing.T) {
		cfg, err := LoadRekeyConfig(oldID.String(), newID.String(), []string{backupID.Recipient().String()})
		if err != nil {
			t.Fatalf("LoadRekeyConfig: %v", err)
		}
		if cfg.OldIdentity != oldID.String() || cfg.NewIdentity != newID.String() || len(cfg.NewBackups) != 1 {
			t.Fatalf("unexpected RekeyConfig: %+v", cfg)
		}
	})

	t.Run("env file overrides", func(t *testing.T) {
		t.Setenv("ARCHIE_OLD_AGE_IDENTITY_FILE", oldFile)
		t.Setenv("ARCHIE_NEW_AGE_IDENTITY_FILE", newFile)
		cfg, err := LoadRekeyConfig("", "", nil)
		if err != nil {
			t.Fatalf("LoadRekeyConfig from *_FILE: %v", err)
		}
		if cfg.OldIdentity != oldID.String() || cfg.NewIdentity != newID.String() {
			t.Fatalf("unexpected RekeyConfig from files: %+v", cfg)
		}
	})

	t.Run("both env and file rejected", func(t *testing.T) {
		t.Setenv("ARCHIE_OLD_AGE_IDENTITY", oldID.String())
		t.Setenv("ARCHIE_OLD_AGE_IDENTITY_FILE", oldFile)
		t.Setenv("ARCHIE_NEW_AGE_IDENTITY", newID.String())
		if _, err := LoadRekeyConfig("", "", nil); err == nil || !strings.Contains(err.Error(), "not both") {
			t.Fatalf("expected ambiguity error, got %v", err)
		}
	})

	tests := []struct {
		name    string
		oldKey  string
		newKey  string
		backups []string
		wantSub string
	}{
		{name: "empty old", oldKey: "", newKey: newID.String(), wantSub: "old age identity is required"},
		{name: "empty new", oldKey: oldID.String(), newKey: "", wantSub: "new age identity is required"},
		{name: "invalid old", oldKey: "not-an-age-key", newKey: newID.String(), wantSub: "old age identity"},
		{name: "invalid new", oldKey: oldID.String(), newKey: "not-an-age-key", wantSub: "new age identity"},
		{name: "invalid backup", oldKey: oldID.String(), newKey: newID.String(), backups: []string{"bad-recipient"}, wantSub: "backup recipient"},
		{name: "identical keys", oldKey: oldID.String(), newKey: oldID.String(), wantSub: "must be distinct"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadRekeyConfig(tc.oldKey, tc.newKey, tc.backups)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("LoadRekeyConfig(%q, %q) = %v, want substring %q", tc.oldKey, tc.newKey, err, tc.wantSub)
			}
		})
	}
}

func TestRekeyRejectsInvalidConfigBeforeOpeningDB(t *testing.T) {
	id := genAgeIdentity(t)
	if err := Rekey(t.Context(), "", RekeyConfig{OldIdentity: id.String(), NewIdentity: id.String()}); err == nil {
		t.Fatal("expected error for identical identities")
	}
	other := genAgeIdentity(t)
	if err := Rekey(t.Context(), "", RekeyConfig{OldIdentity: id.String(), NewIdentity: other.String()}); err == nil {
		t.Fatal("expected error when database.url is missing")
	}
}
