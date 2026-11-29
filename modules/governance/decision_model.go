package governance

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/samcharles93/ai-sdk/decide"
	"github.com/samcharles93/ai-sdk/runtime"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/governance/internal/store"
)

// ErrNoDecisionModel means the organisation hasn't chosen its decision model. There
// is no built-in default.
var ErrNoDecisionModel = errors.New("no decision model is set for the organisation")

// Decider puts typed questions to a decision model.
type Decider func(ctx context.Context, req decide.Request) (decide.Response, error)

// DecisionModel returns the organisation's decision model, or ErrNoDecisionModel.
func (m *Module) DecisionModel(ctx context.Context) (Model, error) {
	role, ok, err := m.store.ModelRole(ctx, m.orgID, roleDecision)
	if err != nil {
		return Model{}, err
	}
	if !ok {
		return Model{}, ErrNoDecisionModel
	}
	return m.roleModel(ctx, role), nil
}

// DecisionDecider builds the client for the organisation's decision model. Its
// endpoint and credential come from organisation settings only. Every request
// the client makes goes through transport, so the caller can record what was
// exchanged; nil uses the default transport.
func (m *Module) DecisionDecider(ctx context.Context, transport http.RoundTripper) (Decider, Model, error) {
	model, err := m.DecisionModel(ctx)
	if err != nil {
		return nil, Model{}, err
	}
	auth, err := m.modelAuth(ctx, model)
	if err != nil {
		return nil, Model{}, err
	}
	rt := runtime.NewRuntime(runtime.Config{
		HTTPTransport: transport,
		Providers: map[string]runtime.ProviderConfig{
			roleDecision: {ID: roleDecision, Class: model.Class, BaseURL: model.BaseURL, Auth: auth},
		},
	})
	ref := roleDecision + "/" + model.Model
	return func(ctx context.Context, req decide.Request) (decide.Response, error) {
		resp, err := rt.Decide(ctx, ref, req)
		if err != nil {
			return decide.Response{}, fmt.Errorf("decision model %s: %w", ref, err)
		}
		return resp, nil
	}, model, nil
}

func (m *Module) getDecisionModel(ctx context.Context, _ *struct{}) (*httpapi.Reply[Model], error) {
	model, err := m.DecisionModel(ctx)
	switch {
	case errors.Is(err, ErrNoDecisionModel):
		return nil, huma.NewError(http.StatusNotFound, err.Error())
	case err != nil:
		m.log.ErrorContext(ctx, "read decision model", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't read the decision model")
	}
	return httpapi.OK(model), nil
}

func (m *Module) putDecisionModel(ctx context.Context, in *struct{ Body Model }) (*httpapi.Reply[Model], error) {
	model, err := m.modelOf(ctx, in.Body)
	if err != nil {
		return nil, err
	}
	if err := m.store.PutModelRole(ctx, store.ModelRole{
		OrgID: m.orgID, Role: roleDecision, ProviderID: model.ProviderID, Model: model.Model,
	}); err != nil {
		if errors.Is(err, store.ErrNoProvider) {
			return nil, huma.NewError(http.StatusBadRequest, fmt.Sprintf("no provider with id %s", model.ProviderID))
		}
		m.log.ErrorContext(ctx, "put decision model", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't save the decision model")
	}
	m.auditSetting(ctx, "settings.decision_model.update", "decision_model", "",
		map[string]any{"provider_id": model.ProviderID, "model": model.Model})
	return httpapi.OK(model), nil
}

func (m *Module) deleteDecisionModel(ctx context.Context, _ *struct{}) (*struct{}, error) {
	found, err := m.store.DeleteModelRole(ctx, m.orgID, roleDecision)
	if err != nil {
		m.log.ErrorContext(ctx, "delete decision model", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't delete the decision model")
	}
	if !found {
		return nil, huma.NewError(http.StatusNotFound, "no decision model is set")
	}
	m.auditSetting(ctx, "settings.decision_model.delete", "decision_model", "", nil)
	return nil, nil
}

func (m *Module) registerDecisionModel(api huma.API) {
	tags := []string{"Governance"}
	httpapi.Register(api, httpapi.Authorized(ActionRead, KindSettings), huma.Operation{
		OperationID: "get-decision-model", Method: http.MethodGet, Path: "/api/settings/decision-model",
		Summary: "Get the decision model the guards ask", Tags: tags,
	}, m.getDecisionModel)
	httpapi.Register(api, httpapi.Authorized(ActionUpdate, KindSettings), huma.Operation{
		OperationID: "put-decision-model", Method: http.MethodPut, Path: "/api/settings/decision-model",
		Summary: "Set the decision model the guards ask", Tags: tags,
	}, m.putDecisionModel)
	httpapi.Register(api, httpapi.Authorized(ActionUpdate, KindSettings), huma.Operation{
		OperationID: "delete-decision-model", Method: http.MethodDelete, Path: "/api/settings/decision-model",
		Summary: "Clear the decision model; guards that need it record that they did not judge", Tags: tags, DefaultStatus: http.StatusNoContent,
	}, m.deleteDecisionModel)
}
