package storepkg

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	domain "github.com/archie-platform/archie-core/internal/domain/storepkg"
	"github.com/archie-platform/archie-core/internal/infrastructure/signedoci"
)

// A catalogue is trusted only when its layer is the one the manifest names
// and the configured key signed exactly those bytes.
func TestVerifyCatalogue(t *testing.T) {
	trusted, signer, _ := ed25519.GenerateKey(nil)
	_, stranger, _ := ed25519.GenerateKey(nil)
	valid := []byte(`{"issued_at":"2026-01-01T00:00:00Z","packages":[{"name":"github","reference":"ghcr.io/x/github","digest":"sha256:` + zeros + `"}]}`)
	untimed := []byte(`{"packages":[{"name":"github","reference":"ghcr.io/x/github","digest":"sha256:` + zeros + `"}]}`)
	unpinned := []byte(`{"issued_at":"2026-01-01T00:00:00Z","packages":[{"name":"github","reference":"ghcr.io/x/github","digest":"latest"}]}`)

	manifest := func(layer []byte, signature string) ocispec.Manifest {
		return ocispec.Manifest{
			Layers:      []ocispec.Descriptor{{Digest: digest.FromBytes(layer)}},
			Annotations: map[string]string{SignatureAnnotation: signature},
		}
	}
	sign := func(key ed25519.PrivateKey, layer []byte) string {
		return base64.StdEncoding.EncodeToString(ed25519.Sign(key, layer))
	}
	tampered := append([]byte(nil), valid...)
	tampered[len(tampered)-3] = 'x'

	cases := []struct {
		name     string
		manifest ocispec.Manifest
		layer    []byte
		ok       bool
	}{
		{"signed by the trusted key", manifest(valid, sign(signer, valid)), valid, true},
		{"layer swapped after signing", manifest(valid, sign(signer, valid)), tampered, false},
		{"layer and digest swapped together", manifest(tampered, sign(signer, valid)), tampered, false},
		{"signed by another key", manifest(valid, sign(stranger, valid)), valid, false},
		{"unsigned", manifest(valid, ""), valid, false},
		{"an entry without a digest pin", manifest(unpinned, sign(signer, unpinned)), unpinned, false},
		{"a signed catalogue with no issue time", manifest(untimed, sign(signer, untimed)), untimed, false},
	}
	for _, tc := range cases {
		_, err := verifyCatalogue(tc.manifest, tc.layer, trusted)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}

type staticCatalogue struct{ catalogue domain.Catalogue }

func (s staticCatalogue) Fetch(context.Context) (domain.Catalogue, error) {
	return s.catalogue, nil
}

// verifiedCatalogue signs a catalogue layer issued at issuedAt and returns
// it as verifyCatalogue decoded it, so the test holds a catalogue whose
// signature verifies.
func verifiedCatalogue(t *testing.T, key ed25519.PublicKey, signer ed25519.PrivateKey, issuedAt string) domain.Catalogue {
	t.Helper()
	layer := []byte(`{"issued_at":"` + issuedAt + `","packages":[{"name":"github","reference":"ghcr.io/x/github","digest":"sha256:` + zeros + `"}]}`)
	manifest := ocispec.Manifest{
		Layers:      []ocispec.Descriptor{{Digest: digest.FromBytes(layer)}},
		Annotations: map[string]string{SignatureAnnotation: base64.StdEncoding.EncodeToString(ed25519.Sign(signer, layer))},
	}
	catalogue, err := verifyCatalogue(manifest, layer, key)
	if err != nil {
		t.Fatalf("verify catalogue issued %s: %v", issuedAt, err)
	}
	return catalogue
}

// A replayed catalogue is refused: the signature proves an older catalogue
// is genuine, so the freshness mark is what stops it, and the mark that
// refuses it survives a restart.
func TestFetchRefusesReplayedCatalogue(t *testing.T) {
	trusted, signer, _ := ed25519.GenerateKey(nil)
	mark := &signedoci.FileFreshness{Path: filepath.Join(t.TempDir(), "catalogue", "freshness.json")}
	newer := verifiedCatalogue(t, trusted, signer, "2026-01-02T00:00:00Z")
	older := verifiedCatalogue(t, trusted, signer, "2026-01-01T00:00:00Z")

	// The newest catalogue is accepted and recorded.
	current := domain.FreshCatalogueSource{Source: staticCatalogue{newer}, Freshness: mark}
	if _, err := current.Fetch(t.Context()); err != nil {
		t.Fatalf("newest catalogue: %v", err)
	}
	// The older one is validly signed -- the signature alone does not stop a
	// replay -- and is refused as stale.
	replay := domain.FreshCatalogueSource{Source: staticCatalogue{older}, Freshness: mark}
	if _, err := replay.Fetch(t.Context()); !errors.Is(err, domain.ErrCatalogueStale) {
		t.Fatalf("replayed catalogue: err = %v, want ErrCatalogueStale", err)
	}
	// The mark is durable: a fresh reader over the same file, as after a
	// restart, still refuses the older catalogue and still accepts the new.
	restarted := domain.FreshCatalogueSource{Source: staticCatalogue{older}, Freshness: &signedoci.FileFreshness{Path: mark.Path}}
	if _, err := restarted.Fetch(t.Context()); !errors.Is(err, domain.ErrCatalogueStale) {
		t.Fatalf("after restart: err = %v, want ErrCatalogueStale", err)
	}
	if _, err := (domain.FreshCatalogueSource{Source: staticCatalogue{newer}, Freshness: &signedoci.FileFreshness{Path: mark.Path}}).Fetch(t.Context()); err != nil {
		t.Fatalf("after restart, newest catalogue: %v", err)
	}
}

const zeros = "0000000000000000000000000000000000000000000000000000000000000000"

// verifyCatalogue checks, as signedoci.Fetch does, the layer is the one the manifest names and that the
// key signed it, then decodes it.
func verifyCatalogue(image ocispec.Manifest, layer []byte, key ed25519.PublicKey) (domain.Catalogue, error) {
	if err := signedoci.Verify(image, layer, key, SignatureAnnotation); err != nil {
		return domain.Catalogue{}, fmt.Errorf("catalogue: %w", err)
	}
	return decodeCatalogue(layer)
}
