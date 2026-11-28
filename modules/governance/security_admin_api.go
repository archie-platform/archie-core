package governance

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
)

// securityAdminState is what a session can do with security administration
// right now: whether it is granted, and whether this session has activated it.
type securityAdminState struct {
	Held      bool       `json:"held" doc:"Whether security administration is granted to you"`
	Active    bool       `json:"active" doc:"Whether this session has activated it with a passkey assertion"`
	ExpiresAt *time.Time `json:"expires_at,omitempty" doc:"When the activation lapses, so the dashboard can tell you before it does"`
}

// PasskeyPrompt is the passkey request a person answers to activate security
// administration.
type PasskeyPrompt struct {
	Token   string         `json:"token" doc:"The ceremony token to send back with the assertion"`
	Options jsontext.Value `json:"options" doc:"The assertion request to hand to the browser's WebAuthn API"`
}

type securityAdminActivateInput struct {
	Body struct {
		Token      string         `json:"token" doc:"The token the ceremony was started with"`
		Credential jsontext.Value `json:"credential" doc:"The passkey assertion, as the browser serialised it"`
	}
}

// RegisterSecurityAdmin adds the routes that activate security administration
// for the caller's session and report its state, so the dashboard can ask for
// the passkey assertion before an edit that needs it.
func (m *Module) RegisterSecurityAdmin(api huma.API) {
	s := m.security()
	tags := []string{"Access"}
	op := func(id, method, path, summary string, status int) huma.Operation {
		return huma.Operation{
			OperationID: id, Method: method, Path: path, Summary: summary,
			Tags: tags, DefaultStatus: status, MaxBodyBytes: 64 << 10,
		}
	}
	// Activation acts on the caller's own account, so the self-service grant
	// decides whether it may try; the capability decides what it gets.
	httpapi.Register(api, httpapi.Authorized(ActionCreate, KindAccount), op("begin-security-admin-activation", http.MethodPost, "/api/security-admin/activation/begin", "Start the passkey assertion that activates security administration", 0), s.beginActivity)
	httpapi.Register(api, httpapi.Authorized(ActionCreate, KindAccount), op("activate-security-admin", http.MethodPost, "/api/security-admin/activation", "Activate security administration for this session", 0), s.activateActivity)
	httpapi.Register(api, httpapi.Authorized(ActionRead, KindAccount), op("get-security-admin-activation", http.MethodGet, "/api/security-admin/activation", "Report this session's security administration state", 0), s.readActivity)
}

func (s *securityAdmin) beginActivity(ctx context.Context, _ *struct{}) (*httpapi.Reply[PasskeyPrompt], error) {
	ceremony, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	return httpapi.OK(PasskeyPrompt{Token: ceremony.Token, Options: jsontext.Value(ceremony.Options)}), nil
}

func (s *securityAdmin) activateActivity(ctx context.Context, in *securityAdminActivateInput) (*httpapi.Reply[securityAdminState], error) {
	a, err := s.activate(ctx, in.Body.Token, []byte(in.Body.Credential))
	if err != nil {
		return nil, err
	}
	expires := a.ExpiresAt
	return httpapi.OK(securityAdminState{Held: true, Active: true, ExpiresAt: &expires}), nil
}

func (s *securityAdmin) readActivity(ctx context.Context, _ *struct{}) (*httpapi.Reply[securityAdminState], error) {
	state, err := s.state(ctx)
	if err != nil {
		return nil, err
	}
	return httpapi.OK(state), nil
}
