package modelcatalog

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/archie-platform/archie-core/internal/config"
	"github.com/archie-platform/archie-core/internal/secret"
)

// RefreshInterval is how often a running service re-reads the catalogue.
const RefreshInterval = time.Hour

// Catalog holds the last model catalogue a service loaded.
type Catalog struct {
	cachePath string

	mu       sync.RWMutex
	snapshot Snapshot
}

// NewCatalog caches the catalogue beside the config file at cfgPath.
func NewCatalog(cfgPath string) *Catalog {
	return &Catalog{cachePath: filepath.Join(filepath.Dir(cfgPath), "models.json")}
}

// State returns the loaded snapshot.
func (c *Catalog) State() Snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot
}

// Set records a loaded snapshot.
func (c *Catalog) Set(snapshot Snapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshot = snapshot
}

// Fetch reads the catalogue, resolving provider keys through getenv.
func (c *Catalog) Fetch(ctx context.Context, getenv func(string) string, configured map[string]config.Provider) (Snapshot, error) {
	return Load(ctx, Options{CachePath: c.cachePath, Getenv: getenv, Configured: configured})
}

// Every runs fn every interval until ctx ends.
func Every(ctx context.Context, interval time.Duration, fn func()) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				fn()
			}
		}
	}()
}

// Apply layers the catalogue's providers and model limits under cfg's
// own and returns the catalogue's model references, sorted.
func Apply(cfg *config.Config, snapshot Snapshot) []string {
	discovered := make(map[string]config.Provider, len(snapshot.Providers))
	limits := make(map[string]config.ModelLimits)
	var models []string
	for _, provider := range snapshot.Providers {
		discovered[provider.ID] = config.Provider{
			Class: provider.Class, APIKeyEnv: provider.APIKeyEnv, BaseURL: provider.BaseURL,
		}
		for _, model := range provider.Models {
			ref := provider.ID + "/" + model.ID
			models = append(models, ref)
			limits[ref] = config.ModelLimits{ContextWindow: model.ContextWindow, MaxOutputTokens: model.MaxOutputTokens, Reasoning: model.Reasoning}
		}
	}
	cfg.ModelLimits = limits
	cfg.Providers = mergeProviders(discovered, cfg.Providers)

	slices.Sort(models)
	return models
}

func mergeProviders(base, overrides map[string]config.Provider) map[string]config.Provider {
	merged := make(map[string]config.Provider, len(base)+len(overrides))
	maps.Copy(merged, base)
	for id, override := range overrides {
		resolved := merged[id]
		if override.Class != "" {
			resolved.Class = override.Class
		}
		if override.APIKeyEnv != "" {
			resolved.APIKeyEnv = override.APIKeyEnv
		}
		if override.APIKey != (secret.SecretRef{}) {
			resolved.APIKey = override.APIKey
		}
		if override.BaseURL != "" {
			resolved.BaseURL = override.BaseURL
		}
		if override.Disabled {
			resolved.Disabled = true
		}
		merged[id] = resolved
	}
	return merged
}
