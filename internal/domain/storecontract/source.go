package storecontract

import (
	"context"

	"github.com/archie-platform/archie-core/internal/domain/source"
)

// SourceStore persists capture sources keyed by path. Secrets are encrypted
// at rest; signing transitions use an expected-from guard.
type SourceStore interface {
	InsertSource(ctx context.Context, s source.Source) error
	// GetSource returns (nil, nil) for an unknown path.
	GetSource(ctx context.Context, path string) (*source.Source, error)
	ListSources(ctx context.Context) ([]source.Source, error)
	SetSourceSigning(ctx context.Context, path string, from, to source.Signing) error
	SetSourceSecret(ctx context.Context, path, secret string) error
	SetSourceName(ctx context.Context, path, name string) error
	SetSourceDeliveryHeader(ctx context.Context, path, header string) error
	// DeleteSource refuses with ErrSourceInUse while an armed binding fires
	// on the source.
	DeleteSource(ctx context.Context, path string) error
}
