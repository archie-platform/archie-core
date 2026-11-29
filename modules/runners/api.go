package runners

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/runners/internal/store"
)

const (
	defaultTokenTTL = 24 * time.Hour
	maxTokenTTL     = 30 * 24 * time.Hour
	defaultWait     = 25 * time.Second
	maxWait         = 55 * time.Second
	maxLogLines     = 1000
	maxLogLine      = 8 << 10
)

// Register adds the runner API. The operations an operator uses are
// administrator-only. The operations a runner calls take no user session: they
// carry the runner's own credential, which each handler checks before it does
// anything.
func (m *Module) Register(api huma.API) {
	guarded := httpapi.Authorized(governance.ActionUpdate, governance.KindConnector)
	read := httpapi.Authorized(governance.ActionRead, governance.KindConnector)
	tags := []string{"Runners"}
	httpapi.Register(api, guarded, huma.Operation{
		OperationID: "create-runner-token", Method: http.MethodPost, Path: "/api/runner-tokens",
		Summary: "Create a one-time token that registers a runner with the given labels", Tags: tags,
	}, m.createToken)
	httpapi.Register(api, read, huma.Operation{
		OperationID: "list-runners", Method: http.MethodGet, Path: "/api/runners",
		Summary: "List the registered runners", Tags: tags,
	}, m.listRunners)
	httpapi.Register(api, guarded, huma.Operation{
		OperationID: "revoke-runner", Method: http.MethodDelete, Path: "/api/runners/{id}",
		Summary: "Revoke a runner's credential", Tags: tags, DefaultStatus: http.StatusNoContent,
	}, m.revokeRunner)
	httpapi.Register(api, read, huma.Operation{
		OperationID: "get-runner-job", Method: http.MethodGet, Path: "/api/runner-jobs/{id}",
		Summary: "Show a runner job and its logs", Tags: tags,
	}, m.getJob)

	httpapi.Register(api, httpapi.Public(), huma.Operation{
		OperationID: "register-runner", Method: http.MethodPost, Path: "/api/runner/register",
		Summary: "Exchange a registration token for a runner credential", Tags: tags,
	}, m.registerRunner)
	httpapi.Register(api, httpapi.Public(), huma.Operation{
		OperationID: "lease-runner-job", Method: http.MethodPost, Path: "/api/runner/lease",
		Summary: "Long-poll for a judged action to run, authenticated by the runner credential", Tags: tags,
	}, m.leaseJob)
	httpapi.Register(api, httpapi.Public(), huma.Operation{
		OperationID: "log-runner-job", Method: http.MethodPost, Path: "/api/runner/jobs/{id}/logs",
		Summary: "Append log lines to a leased job and extend its lease", Tags: tags, DefaultStatus: http.StatusNoContent,
	}, m.logJob)
	httpapi.Register(api, httpapi.Public(), huma.Operation{
		OperationID: "complete-runner-job", Method: http.MethodPost, Path: "/api/runner/jobs/{id}/result",
		Summary: "Report the result of a leased job", Tags: tags, DefaultStatus: http.StatusNoContent,
	}, m.completeJob)
}

type tokenInput struct {
	Body struct {
		Labels     []string `json:"labels" minItems:"1" doc:"The labels the runner carries; an installation's runner label must match one"`
		TTLSeconds int      `json:"ttl_seconds,omitzero" minimum:"60" doc:"How long the token works. Default: 24 hours"`
	}
}

// TokenReply is a new registration token, shown once.
type TokenReply struct {
	Token     string    `json:"token" doc:"Shown once; give it to the runner to register"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (m *Module) createToken(ctx context.Context, in *tokenInput) (*httpapi.Reply[TokenReply], error) {
	ttl := defaultTokenTTL
	if in.Body.TTLSeconds > 0 {
		ttl = min(time.Duration(in.Body.TTLSeconds)*time.Second, maxTokenTTL)
	}
	token, expires, err := m.NewToken(ctx, in.Body.Labels, ttl, governance.CallerID(ctx))
	if err != nil {
		m.log.WarnContext(ctx, "create runner token", "error", err)
		return nil, huma.NewError(http.StatusBadRequest, err.Error())
	}
	return httpapi.OK(TokenReply{Token: token, ExpiresAt: expires}), nil
}

func (m *Module) listRunners(ctx context.Context, _ *struct{}) (*httpapi.Reply[[]Runner], error) {
	out, err := m.Runners(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "list runners", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't read the runners")
	}
	return httpapi.OK(out), nil
}

type runnerInput struct {
	ID uuid.UUID `path:"id"`
}

func (m *Module) revokeRunner(ctx context.Context, in *runnerInput) (*struct{}, error) {
	found, err := m.Revoke(ctx, in.ID)
	if err != nil {
		m.log.ErrorContext(ctx, "revoke runner", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't revoke the runner")
	}
	if !found {
		return nil, huma.NewError(http.StatusNotFound, "no such runner")
	}
	return nil, nil //nolint:nilnil // a 204 has no body
}

func (m *Module) getJob(ctx context.Context, in *runnerInput) (*httpapi.Reply[JobView], error) {
	v, err := m.JobView(ctx, in.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, huma.NewError(http.StatusNotFound, "no such job")
	}
	if err != nil {
		m.log.ErrorContext(ctx, "read runner job", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't read the job")
	}
	return httpapi.OK(v), nil
}

type registerInput struct {
	Body struct {
		Token string `json:"token" doc:"The registration token"`
		Name  string `json:"name" minLength:"1" maxLength:"128" doc:"What the runner calls itself"`
	}
}

// Registration is the runner and the credential it presents from now on.
type Registration struct {
	Runner     Runner `json:"runner"`
	Credential string `json:"credential" doc:"Shown once; the runner presents it as a bearer token"`
}

func (m *Module) registerRunner(ctx context.Context, in *registerInput) (*httpapi.Reply[Registration], error) {
	r, credential, err := m.Enrol(ctx, in.Body.Token, in.Body.Name)
	switch {
	case errors.Is(err, ErrBadToken):
		return nil, huma.NewError(http.StatusUnauthorized, ErrBadToken.Error())
	case err != nil:
		m.log.ErrorContext(ctx, "register runner", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't register the runner")
	}
	return httpapi.OK(Registration{Runner: r, Credential: credential}), nil
}

// credentialInput carries the runner credential.
type credentialInput struct {
	Authorization string `header:"Authorization" required:"false" doc:"Bearer, then the runner credential"`
}

func (m *Module) authenticate(ctx context.Context, in credentialInput) (store.Runner, error) {
	credential, ok := strings.CutPrefix(in.Authorization, "Bearer ")
	if !ok {
		return store.Runner{}, huma.NewError(http.StatusUnauthorized, ErrUnauthenticated.Error())
	}
	r, err := m.Authenticate(ctx, credential)
	switch {
	case errors.Is(err, ErrUnauthenticated):
		return store.Runner{}, huma.NewError(http.StatusUnauthorized, ErrUnauthenticated.Error())
	case err != nil:
		m.log.ErrorContext(ctx, "authenticate runner", "error", err)
		return store.Runner{}, huma.NewError(http.StatusServiceUnavailable, "authentication is unavailable")
	}
	return r, nil
}

type leaseInput struct {
	credentialInput
	Body struct {
		WaitSeconds int `json:"wait_seconds,omitzero" minimum:"0" doc:"How long to wait for a job. Default: 25"`
	}
}

// LeaseReply is the job leased to the runner, absent when none arrived within
// the wait.
type LeaseReply struct {
	Lease *Lease `json:"lease,omitzero"`
}

func (m *Module) leaseJob(ctx context.Context, in *leaseInput) (*httpapi.Reply[LeaseReply], error) {
	r, err := m.authenticate(ctx, in.credentialInput)
	if err != nil {
		return nil, err
	}
	wait := defaultWait
	if in.Body.WaitSeconds > 0 {
		wait = min(time.Duration(in.Body.WaitSeconds)*time.Second, maxWait)
	}
	l, err := m.LeaseJob(ctx, r, wait)
	if err != nil {
		m.log.ErrorContext(ctx, "lease runner job", "runner", r.ID, "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't lease a job")
	}
	return httpapi.OK(LeaseReply{Lease: l}), nil
}

type logInput struct {
	credentialInput
	ID   uuid.UUID `path:"id"`
	Body struct {
		Token uuid.UUID `json:"token" doc:"The lease token the job was leased under"`
		Lines []string  `json:"lines,omitzero" maxItems:"1000"`
	}
}

func (m *Module) logJob(ctx context.Context, in *logInput) (*struct{}, error) {
	r, err := m.authenticate(ctx, in.credentialInput)
	if err != nil {
		return nil, err
	}
	lines := make([]string, 0, min(len(in.Body.Lines), maxLogLines))
	for _, l := range in.Body.Lines {
		if len(lines) == maxLogLines {
			break
		}
		lines = append(lines, truncate(l, maxLogLine))
	}
	return nil, m.leaseError(ctx, r, m.Heartbeat(ctx, r, in.ID, in.Body.Token, lines))
}

type resultInput struct {
	credentialInput
	ID   uuid.UUID `path:"id"`
	Body struct {
		Token  uuid.UUID               `json:"token" doc:"The lease token the job was leased under"`
		Result connectors.RemoteResult `json:"result"`
	}
}

func (m *Module) completeJob(ctx context.Context, in *resultInput) (*struct{}, error) {
	r, err := m.authenticate(ctx, in.credentialInput)
	if err != nil {
		return nil, err
	}
	return nil, m.leaseError(ctx, r, m.Submit(ctx, r, in.ID, in.Body.Token, in.Body.Result))
}

// leaseError maps a refused or failed write to its response.
func (m *Module) leaseError(ctx context.Context, r store.Runner, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrNotLeased):
		return huma.NewError(http.StatusConflict, ErrNotLeased.Error())
	}
	m.log.ErrorContext(ctx, "runner job write", "runner", r.ID, "error", err)
	return huma.NewError(http.StatusInternalServerError, "couldn't record the report")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
