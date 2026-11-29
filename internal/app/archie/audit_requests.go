package archie

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/events"
	"github.com/archie-platform/archie-core/modules/governance"
)

const (
	categoryAPI = "api"
	// anonymous is the actor of a request that presented no accepted
	// credential.
	anonymous = "anonymous"
)

// requestAuditor records HTTP requests as audit events. The insert is best
// effort: a failure is logged and never reaches the response.
type requestAuditor struct {
	rec audit.Recorder
	log *slog.Logger
}

var _ httpapi.Auditor = requestAuditor{}

// newAuditedAPI returns the API on mux with every state-changing request
// recorded in auditLog, and the recorder for routes served outside the API.
func newAuditedAPI(mux *http.ServeMux, log *slog.Logger, auditLog *audit.Module, settings *governance.Module, adminTokenSHA256 string) (huma.API, requestAuditor) {
	requests := requestAuditor{rec: auditLog, log: log.With("module", "audit")}
	api := httpapi.New(mux, buildinfo.Version, settings.Authenticator(adminTokenSHA256), settings, requests)
	return api, requests
}

// Record writes r as an "api" event whose action is the operation ID.
func (a requestAuditor) Record(ctx context.Context, r httpapi.Request) {
	actor, kind := anonymous, ""
	if p, ok := governance.PrincipalFromContext(ctx); ok && p.IdentityID != "" {
		actor, kind = string(p.IdentityID), string(p.Kind)
	}
	a.emit(ctx, audit.Event{
		Category:     categoryAPI,
		Action:       r.OperationID,
		ActorID:      actor,
		ActorKind:    kind,
		ResourceKind: r.Kind,
		ResourceID:   r.ResourceID,
		Outcome:      auditOutcome(r.Outcome),
		Detail:       map[string]any{"method": r.Method, "path": r.Path, "status": r.Status},
	})
}

// emit detaches ctx from the client's cancellation so a request that hung up
// still leaves its event.
func (a requestAuditor) emit(ctx context.Context, e audit.Event) {
	audit.Emit(context.WithoutCancel(ctx), a.rec, a.log, e)
}

// auditOutcome maps a request outcome onto the values other audit events use.
func auditOutcome(o httpapi.Outcome) string {
	switch o {
	case httpapi.OutcomeSucceeded:
		return "success"
	case httpapi.OutcomeDenied:
		return "denied"
	}
	return "failure"
}

// mountWebhooks serves the webhook intake on mux. The intake sits outside the
// API, so its requests are recorded here.
func (a requestAuditor) mountWebhooks(mux *http.ServeMux, hear *events.Module) {
	intake := http.NewServeMux()
	hear.Routes(intake)
	mux.Handle("/hooks/", a.auditRaw("receive-webhook", string(governance.KindSource), intake))
}

// auditRaw records every request to h that changes state, for routes served
// outside the API. Requests are recorded after h answers, so h still decides
// the response, including what it verifies before it parses anything.
// operation names the event's action, kind its resource kind.
func (a requestAuditor) auditRaw(operation, kind string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		h.ServeHTTP(rec, r)
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			return
		}
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		a.emit(r.Context(), audit.Event{
			Category:     categoryAPI,
			Action:       operation,
			ActorID:      anonymous,
			ResourceKind: kind,
			ResourceID:   r.PathValue("sourceID"),
			Outcome:      auditOutcome(httpapi.OutcomeOf(status)),
			// The matched pattern stands in for the path: a webhook alias in the
			// URL works as a credential.
			Detail: map[string]any{"method": r.Method, "path": routePattern(r), "status": status},
		})
	})
}

// routePattern is the pattern that served r, without its method.
func routePattern(r *http.Request) string {
	_, path, found := strings.Cut(r.Pattern, " ")
	if !found {
		return r.Pattern
	}
	return path
}

// statusWriter remembers the status a handler wrote.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
