package governance

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/runtime"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
)

// providerListTimeout bounds the call to a provider's own model listing, so
// an unreachable endpoint returns the catalogue part instead of holding the
// request open.
const providerListTimeout = 10 * time.Second

// maxProviderListBytes caps the listing read from a provider.
const maxProviderListBytes = 4 << 20

// Where a listed model came from.
const (
	modelSourceCatalogue = "catalogue"
	modelSourceProvider  = "provider"
)

// ModelCost is a model's list price in USD per million tokens, as the
// catalogue publishes it. A zero field means no published price.
type ModelCost struct {
	Input      float64 `json:"input,omitempty"`
	Output     float64 `json:"output,omitempty"`
	CacheRead  float64 `json:"cache_read,omitempty"`
	CacheWrite float64 `json:"cache_write,omitempty"`
}

// ProviderModel is a model found for a provider.
type ProviderModel struct {
	ID              string `json:"id"`
	Name            string `json:"name,omitempty"`
	ContextWindow   int    `json:"context_window,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	// Cost is set only when the catalogue publishes a price.
	Cost   *ModelCost `json:"cost,omitempty"`
	Source string     `json:"source" enum:"catalogue,provider" doc:"catalogue: the published model catalogue; provider: the provider's own listing"`
}

// ProviderModels is the models found for a provider.
type ProviderModels struct {
	Models []ProviderModel `json:"models"`
	// Error says why the provider's own listing is missing. The catalogue
	// models are still returned.
	Error string `json:"error,omitempty"`
}

// listsOwnModels reports whether a class serves an OpenAI-style GET /models.
func listsOwnModels(class string) bool {
	return class == "openai" || class == "openai-compatible"
}

// fetchProviderModels reads the model ids a provider lists at GET
// {baseURL}/models. The returned error never carries the token or the URL.
func fetchProviderModels(ctx context.Context, client *http.Client, baseURL, token string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, providerListTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/models", nil)
	if err != nil {
		return nil, errors.New("the provider's base URL is invalid")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("the provider didn't answer in time")
		}
		return nil, errors.New("couldn't reach the provider")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the provider's model listing answered %d", resp.StatusCode)
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, maxProviderListBytes), &body); err != nil {
		return nil, errors.New("the provider's model listing isn't an OpenAI-style list")
	}
	ids := make([]string, 0, len(body.Data))
	for _, d := range body.Data {
		if id := strings.TrimSpace(d.ID); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// mergeProviderModels returns the catalogue models plus the provider's own ids
// the catalogue doesn't know, sorted by id.
func mergeProviderModels(known []runtime.ModelInfo, listed []string) []ProviderModel {
	out := make([]ProviderModel, 0, len(known)+len(listed))
	seen := make(map[string]struct{}, len(known)+len(listed))
	for _, info := range known {
		seen[info.ID] = struct{}{}
		pm := ProviderModel{
			ID: info.ID, Name: info.Name, Source: modelSourceCatalogue,
			ContextWindow: info.ContextWindow, MaxOutputTokens: info.MaxOutputTokens,
		}
		if info.Cost != (runtime.CostConfig{}) {
			pm.Cost = &ModelCost{
				Input: info.Cost.Input, Output: info.Cost.Output,
				CacheRead: info.Cost.CacheRead, CacheWrite: info.Cost.CacheWrite,
			}
		}
		out = append(out, pm)
	}
	for _, id := range listed {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, ProviderModel{ID: id, Source: modelSourceProvider})
	}
	slices.SortFunc(out, func(a, b ProviderModel) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func (m *Module) listProviderModels(ctx context.Context, in *struct {
	ID string `path:"id" format:"uuid"`
},
) (*httpapi.Reply[ProviderModels], error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, huma.NewError(http.StatusBadRequest, "a provider id is a UUID")
	}
	p, ok, err := m.store.ProviderByID(ctx, m.orgID, id)
	if err != nil {
		m.log.ErrorContext(ctx, "read model provider", "provider_id", id, "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't read the model provider")
	}
	if !ok {
		return nil, huma.NewError(http.StatusNotFound, "no such model provider")
	}
	out := ProviderModels{}
	var listed []string
	if listsOwnModels(p.Class) {
		out.Error = "couldn't read the provider's credential"
		if auth, err := m.modelAuth(ctx, Model{APIKeyCredentialID: credentialIDPtr(p.APIKeyCredentialID)}); err == nil {
			// Redirects are refused so the credential is only ever sent to the
			// base URL the operator saved.
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			listed, err = fetchProviderModels(ctx, client, p.BaseURL, auth.APIKey)
			out.Error = ""
			if err != nil {
				out.Error = err.Error()
			}
		}
		if out.Error != "" {
			m.log.WarnContext(ctx, "list the provider's models", "provider_id", id)
		}
	}
	out.Models = mergeProviderModels(m.catalogueModels(ctx, p.Class, p.Name), listed)
	return httpapi.OK(out), nil
}
