package governance

import (
	"context"
	"time"

	"github.com/samcharles93/ai-sdk/catalog"
	"github.com/samcharles93/ai-sdk/runtime"
)

// catalogueTimeout bounds the one catalogue read, which fetches over the
// network only when the cache file is missing or stale.
const catalogueTimeout = 20 * time.Second

// UseModelCatalogue gives the module the file to cache the published model
// catalogue in. Without it a model carries no size, and a caller that has to
// fit inside the model's window falls back to its own default.
func (m *Module) UseModelCatalogue(cachePath string) {
	m.cataloguePath = cachePath
}

// loadCatalogue returns the published model catalogue, or nil when none is
// configured or it can't be read. The read happens once, so a failure isn't
// retried until the process restarts.
func (m *Module) loadCatalogue(ctx context.Context) *runtime.Runtime {
	if m.cataloguePath == "" {
		return nil
	}
	m.catalogueOnce.Do(func() {
		rt := runtime.NewRuntime(runtime.Config{CatalogCachePath: m.cataloguePath})
		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), catalogueTimeout)
		defer cancel()
		if err := rt.LoadCatalog(read); err != nil {
			// Sizes and the model picker are conveniences: a model with none
			// is sized by the caller's default, so this never fails the work
			// that asked.
			m.log.WarnContext(ctx, "read the model catalogue", "error", err)
			return
		}
		m.catalogue = rt
	})
	return m.catalogue
}

// catalogueModels returns the catalogue's models for a provider. The
// provider's class is its catalogue id; a deployment that names a provider of
// its own falls back to its name, which the catalogue normalises the same way.
func (m *Module) catalogueModels(ctx context.Context, class, name string) []runtime.ModelInfo {
	rt := m.loadCatalogue(ctx)
	if rt == nil {
		return nil
	}
	provider := catalog.NormaliseProviderID(class)
	if provider == "" {
		provider = catalog.NormaliseProviderID(name)
	}
	models, err := rt.Models(provider)
	if err != nil {
		return nil
	}
	return models
}

// modelFacts returns a model's context window and output limit in tokens, as
// the catalogue publishes them. Both are zero when it publishes neither, which
// is a normal answer for a self-hosted model rather than a failure.
func (m *Module) modelFacts(ctx context.Context, model Model) (int, int) {
	for _, info := range m.catalogueModels(ctx, model.Class, model.Provider) {
		if info.ID == model.Model {
			return info.ContextWindow, info.MaxOutputTokens
		}
	}
	return 0, 0
}
