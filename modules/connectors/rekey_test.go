package connectors

import (
	"bytes"
	json "encoding/json/v2"
	"errors"
	"testing"

	"filippo.io/age"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

func generateTestSealer(t *testing.T, backups ...string) (*seal.Sealer, *age.X25519Identity) {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	s, err := seal.New(id.String(), backups)
	if err != nil {
		t.Fatal(err)
	}
	return s, id
}

// TestRekeyCredentialRowRotatesAndPreservesLabelBinding guards credential key
// rotation: re-sealed rows open under the new key (and backup recipient) with
// the original plaintext and label, no longer open under the old key, and refuse
// wrong keys or cross-owner row tampering.
func TestRekeyCredentialRowRotatesAndPreservesLabelBinding(t *testing.T) {
	oldSealer, _ := generateTestSealer(t)
	_, backupID := generateTestSealer(t)
	newSealer, _ := generateTestSealer(t, backupID.Recipient().String())
	backupSealer, err := seal.New(backupID.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	strangerSealer, _ := generateTestSealer(t)

	cases := []struct {
		name  string
		owner store.Owner
		cred  string
		kind  string
	}{
		{name: "instance bearer", owner: store.Owner{Scope: store.ScopeInstance}, cred: "ops-token", kind: "bearer"},
		{name: "org basic", owner: store.Owner{Scope: store.ScopeOrg, OrgID: "org-1"}, cred: "git-basic", kind: "basic"},
		{name: "person age", owner: store.Owner{Scope: store.ScopePerson, PersonID: "user-1"}, cred: "personal-key", kind: "age"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plain, err := json.Marshal(map[string]Field{"token": {Value: "plainly-fake-secret-" + tc.cred}})
			if err != nil {
				t.Fatal(err)
			}
			label := credentialLabel(tc.owner, tc.cred, tc.kind)
			sealed, err := oldSealer.Seal(label, plain)
			if err != nil {
				t.Fatal(err)
			}
			row := store.Credential{
				ID:       uuid.New(),
				Scope:    tc.owner.Scope,
				OrgID:    tc.owner.OrgID,
				PersonID: tc.owner.PersonID,
				Name:     tc.cred,
				Kind:     tc.kind,
				Sealed:   sealed,
			}

			resealed, err := rekeyCredentialRow(row, oldSealer, newSealer)
			if err != nil {
				t.Fatalf("rekeyCredentialRow: %v", err)
			}
			got, err := newSealer.Open(label, resealed)
			if err != nil || !bytes.Equal(got, plain) {
				t.Fatalf("open with new sealer: got=%q err=%v", got, err)
			}
			gotBackup, err := backupSealer.Open(label, resealed)
			if err != nil || !bytes.Equal(gotBackup, plain) {
				t.Fatalf("open with backup sealer: got=%q err=%v", gotBackup, err)
			}
			if _, err := oldSealer.Open(label, resealed); err == nil {
				t.Fatal("resealed credential still opens with old key")
			}
			if _, err := rekeyCredentialRow(row, strangerSealer, newSealer); err == nil {
				t.Fatal("expected wrong-key refusal")
			}

			moved := row
			moved.Name = "other-name"
			if _, err := rekeyCredentialRow(moved, oldSealer, newSealer); !errors.Is(err, seal.ErrWrongLabel) {
				t.Fatalf("expected ErrWrongLabel for moved row, got %v", err)
			}
		})
	}
}

func TestRekeyCredentialsGuardsInputs(t *testing.T) {
	s, _ := generateTestSealer(t)
	if _, err := RekeyCredentials(t.Context(), nil, s, s); err == nil {
		t.Fatal("expected error for nil tx")
	}
	if _, err := rekeyCredentialRow(store.Credential{}, nil, s); err == nil {
		t.Fatal("expected error for nil oldSealer")
	}
	if _, err := rekeyCredentialRow(store.Credential{}, s, nil); err == nil {
		t.Fatal("expected error for nil newSealer")
	}
}
