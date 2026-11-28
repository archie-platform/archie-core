package connectors

import (
	"context"
	"fmt"

	"github.com/archie-platform/archie-core/modules/connectors/internal/catalogue"
)

// MirrorOptions configures offline mirroring of a signed extension catalogue.
type MirrorOptions struct {
	From            string
	VerifyPublicKey string
	DestDir         string
	SignPrivateKey  string
	Auth            CatalogueAuth
}

// MirrorResult describes the signed offline catalogue produced by MirrorCatalogue.
type MirrorResult = catalogue.MirrorResult

// MirroredExtension describes one verified extension binary written to a mirror.
type MirroredExtension = catalogue.MirroredExtension

// DefaultCatalogueSource returns the built-in Archipelago catalogue location
// and base64 Ed25519 trust root.
func DefaultCatalogueSource() (location, publicKey string) {
	return archipelagoLocation, archipelagoKey
}

// GenerateCatalogueKeypair generates an Ed25519 signing keypair encoded as
// base64 private seed and base64 public key.
func GenerateCatalogueKeypair() (seedBase64, pubBase64 string, err error) {
	return catalogue.GenerateKeypair()
}

// MirrorCatalogue verifies the upstream catalogue, downloads all extension
// artifacts, and writes a re-signed offline mirror into opts.DestDir.
func MirrorCatalogue(ctx context.Context, opts MirrorOptions) (MirrorResult, error) {
	from := opts.From
	pubStr := opts.VerifyPublicKey
	if from == "" {
		from = archipelagoLocation
	}
	if pubStr == "" {
		pubStr = archipelagoKey
	}
	verifyKey, err := catalogue.ParseKey(pubStr)
	if err != nil {
		return MirrorResult{}, fmt.Errorf("upstream public key: %w", err)
	}
	signKey, err := catalogue.ParsePrivateKey(opts.SignPrivateKey)
	if err != nil {
		return MirrorResult{}, fmt.Errorf("mirror signing key: %w", err)
	}
	credFn, err := opts.Auth.CredentialFunc()
	if err != nil {
		return MirrorResult{}, fmt.Errorf("registry auth: %w", err)
	}
	f := catalogue.NewFetcher("")
	f.Auth = credFn
	return f.MirrorToDir(ctx, from, opts.DestDir, verifyKey, signKey)
}
