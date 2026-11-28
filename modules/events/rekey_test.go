package events

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"filippo.io/age"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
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

// TestRekeySourceRowRotatesAndPreservesHMACVerification guards HMAC secret
// rotation: re-sealed secrets verify webhooks under the new sealer, open under
// backup recipients, fail under the old or stranger key, and reject moved rows.
func TestRekeySourceRowRotatesAndPreservesHMACVerification(t *testing.T) {
	oldSealer, _ := generateTestSealer(t)
	_, backupID := generateTestSealer(t)
	newSealer, _ := generateTestSealer(t, backupID.Recipient().String())
	backupSealer, err := seal.New(backupID.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	strangerSealer, _ := generateTestSealer(t)

	const secret = "plainly-fake-hmac-secret" //nolint:gosec // test fixture signing secret
	sourceID := uuid.New()
	orgID := "org-1"
	label := secretLabel(orgID, sourceID)
	sealed, err := oldSealer.Seal(label, []byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	row := sealedSourceRow{
		ID:               sourceID,
		OrgID:            orgID,
		HMACSecretSealed: sealed,
	}

	resealed, err := rekeySourceRow(row, oldSealer, newSealer)
	if err != nil {
		t.Fatalf("rekeySourceRow: %v", err)
	}
	got, err := newSealer.Open(label, resealed)
	if err != nil || !bytes.Equal(got, []byte(secret)) {
		t.Fatalf("open with new sealer: got=%q err=%v", got, err)
	}
	gotBackup, err := backupSealer.Open(label, resealed)
	if err != nil || !bytes.Equal(gotBackup, []byte(secret)) {
		t.Fatalf("open with backup sealer: got=%q err=%v", gotBackup, err)
	}
	if _, err := oldSealer.Open(label, resealed); err == nil {
		t.Fatal("resealed source secret still opens with old key")
	}

	// End-to-end HMAC verification check using the re-sealed secret.
	m := &Module{sealer: newSealer}
	src := store.Source{
		ID:               sourceID,
		OrgID:            orgID,
		HMACHeader:       "X-Signature",
		HMACPrefix:       "sha256=",
		HMACSecretSealed: resealed,
	}
	const body = `{"event":"ping"}`
	h := http.Header{}
	h.Set("X-Signature", "sha256="+sign(secret, body))
	if err := m.verifyHMAC(src, h, []byte(body)); err != nil {
		t.Fatalf("verifyHMAC with rekeyed secret: %v", err)
	}

	if _, err := rekeySourceRow(row, strangerSealer, newSealer); err == nil {
		t.Fatal("expected wrong-key refusal")
	}
	moved := row
	moved.OrgID = "other-org"
	if _, err := rekeySourceRow(moved, oldSealer, newSealer); !errors.Is(err, seal.ErrWrongLabel) {
		t.Fatalf("expected ErrWrongLabel for moved row, got %v", err)
	}
}

func TestRekeySourcesGuardsInputs(t *testing.T) {
	s, _ := generateTestSealer(t)
	if _, err := RekeySources(t.Context(), nil, s, s); err == nil {
		t.Fatal("expected error for nil tx")
	}
	if _, err := rekeySourceRow(sealedSourceRow{}, nil, s); err == nil {
		t.Fatal("expected error for nil oldSealer")
	}
	if _, err := rekeySourceRow(sealedSourceRow{}, s, nil); err == nil {
		t.Fatal("expected error for nil newSealer")
	}
}
