package archied

import (
	"slices"
	"strings"

	"github.com/archie-platform/archie-core/internal/infrastructure/modelcatalog"
	"github.com/archie-platform/archie-core/internal/webui"
)

// catalogView renders the usable providers for the published config view,
// sorted by id with each provider's model ids sorted, so the document is
// stable across publishes.
func catalogView(snapshot modelcatalog.Snapshot) []webui.CatalogProviderView {
	view := make([]webui.CatalogProviderView, 0, len(snapshot.Providers))
	for _, provider := range snapshot.Providers {
		models := make([]string, 0, len(provider.Models))
		costs := make(map[string]webui.ModelCostView, len(provider.Models))
		for _, model := range provider.Models {
			models = append(models, model.ID)
			if model.Cost != (modelcatalog.Cost{}) {
				costs[model.ID] = webui.ModelCostView{
					Input: model.Cost.Input, Output: model.Cost.Output,
					CacheRead: model.Cost.CacheRead, CacheWrite: model.Cost.CacheWrite,
				}
			}
		}
		slices.Sort(models)
		view = append(view, webui.CatalogProviderView{
			ID: provider.ID, Name: provider.Name, Class: provider.Class,
			APIKeyEnv: provider.APIKeyEnv, BaseURL: provider.BaseURL, Models: models,
			Costs: costs,
		})
	}
	slices.SortFunc(view, func(a, b webui.CatalogProviderView) int { return strings.Compare(a.ID, b.ID) })
	return view
}
