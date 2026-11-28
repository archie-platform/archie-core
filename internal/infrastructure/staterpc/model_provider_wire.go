package staterpc

import (
	"github.com/archie-platform/archie-core/internal/config"
	pb "github.com/archie-platform/archie-core/internal/contracts/state/v1"
)

// modelProviderToPB describes a provider on the State Store wire. The
// credential reference travels with it: it names where the key lives, not the
// key, and the daemon cannot resolve a model egress credential without it.
func modelProviderToPB(p config.Provider) *pb.ModelProvider {
	return &pb.ModelProvider{
		Class:        p.Class,
		BaseUrl:      p.BaseURL,
		ApiKeyEnv:    p.APIKeyEnv,
		ApiKeyEngine: p.APIKey.Engine,
		ApiKeyKey:    p.APIKey.Key,
	}
}

// modelProviderFromPB rebuilds a provider from the State Store wire.
func modelProviderFromPB(p *pb.ModelProvider) config.Provider {
	return config.Provider{
		Class:     p.GetClass(),
		BaseURL:   p.GetBaseUrl(),
		APIKeyEnv: p.GetApiKeyEnv(),
		APIKey:    config.SecretRef{Engine: p.GetApiKeyEngine(), Key: p.GetApiKeyKey()},
	}
}
