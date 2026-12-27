package events

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpjson"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/runs"
)

// deliveryPolicy answers every delivery with one decision and records who
// asked.
type deliveryPolicy struct {
	decision governance.Decision
	asked    []string
}

func (d *deliveryPolicy) AuthorizeDelivery(_ context.Context, org governance.OrgID, source, addr string) governance.Decision {
	d.asked = append(d.asked, string(org)+" "+source+" "+addr)
	return d.decision
}

// onceInserter stores an event once per source event id, as the table's
// uniqueness constraint does.
type onceInserter struct{ stored map[string]bool }

func (o *onceInserter) Insert(_ context.Context, e store.Event) (bool, error) {
	if o.stored[e.SourceEventID] {
		return false, nil
	}
	o.stored[e.SourceEventID] = true
	return true, nil
}

type noEcho struct{}

func (noEcho) SentBy(context.Context, string, ...string) (uuid.UUID, bool, error) {
	return uuid.Nil, false, nil
}

func (noEcho) RequestByExternalID(context.Context, string, string) (uuid.UUID, bool, error) {
	return uuid.Nil, false, nil
}

func (noEcho) Send(context.Context, string, string, string, string) error { return nil }

type fakeChangeDeliveries struct {
	noEcho
	byNumber map[string]uuid.UUID
}

func (f fakeChangeDeliveries) RequestByExternalID(_ context.Context, channel, externalID string) (uuid.UUID, bool, error) {
	id, ok := f.byNumber[channel+":"+externalID]
	return id, ok, nil
}

type fakeChangeAnswers struct {
	settled []struct {
		id       uuid.UUID
		via      string
		number   string
		approved bool
	}
}

func (f *fakeChangeAnswers) Settle(context.Context, uuid.UUID, governance.Subject, string, bool) (bool, error) {
	return false, nil
}

func (f *fakeChangeAnswers) SettleChangeRequest(_ context.Context, id uuid.UUID, connector, changeNumber string, approved bool) (bool, error) {
	f.settled = append(f.settled, struct {
		id       uuid.UUID
		via      string
		number   string
		approved bool
	}{id: id, via: connector, number: changeNumber, approved: approved})
	return true, nil
}

func TestDispatchSettlesOwnChangeRequestDecisionEvents(t *testing.T) {
	reqID := uuid.New()
	answers := &fakeChangeAnswers{}
	m := &Module{
		reader:     oneSource{connector: "servicenow"},
		deliveries: fakeChangeDeliveries{byNumber: map[string]uuid.UUID{"servicenow:CHG0012345": reqID}},
		answers:    answers,
		log:        slog.New(slog.DiscardHandler),
	}
	evApproved := store.Event{
		ID:                uuid.New(),
		OrgID:             "default",
		SourceID:          hookSource,
		DeclaredEventType: changeApprovedType,
		LinkKey:           sql.NullString{String: "CHG0012345", Valid: true},
		Own:               true,
	}
	if _, err := m.dispatch(t.Context(), nil, evApproved); err != nil {
		t.Fatalf("dispatch approved change event: %v", err)
	}
	evRejected := evApproved
	evRejected.ID = uuid.New()
	evRejected.DeclaredEventType = changeRejectedType
	evRejected.LinkKey = sql.NullString{}
	evRejected.Fields = []byte(`{"number":"CHG0012345"}`)
	if _, err := m.dispatch(t.Context(), nil, evRejected); err != nil {
		t.Fatalf("dispatch rejected change event: %v", err)
	}
	if len(answers.settled) != 2 {
		t.Fatalf("settled count = %d, want 2", len(answers.settled))
	}
	if answers.settled[0].id != reqID || answers.settled[0].via != "servicenow" || answers.settled[0].number != "CHG0012345" || !answers.settled[0].approved {
		t.Fatalf("unexpected first settlement: %+v", answers.settled[0])
	}
	if answers.settled[1].id != reqID || answers.settled[1].approved {
		t.Fatalf("unexpected second settlement: %+v", answers.settled[1])
	}
}

// TestIntakeAppliesTheDeliveryPolicyBeforeStoring guards the webhook entry
// point: a delivery that passes source verification is still refused when the
// per-source, per-address delivery policy denies it or can't be read, and
// nothing is parsed or stored then. A redelivery of a stored event id is
// counted as a duplicate and stored once, so it can't dispatch again.
func TestIntakeAppliesTheDeliveryPolicyBeforeStoring(t *testing.T) {
	const token = "not-a-real-token" //nolint:gosec // fixture bearer token the verifier must accept
	denied := governance.DeniedAt(governance.LevelObject, []string{"hook-allowlist"})
	tests := []struct {
		name       string
		bearer     string
		policy     governance.Decision
		unwired    bool
		deliveries int
		want       int
		wantBody   string
		wantStored int
		wantAsked  []string
	}{
		{name: "an allowed delivery is stored", bearer: token, policy: governance.Allowed(), deliveries: 1, want: http.StatusAccepted, wantBody: `"stored":1`, wantStored: 1, wantAsked: []string{"org-sys " + hookID.String() + " 203.0.113.9"}},
		{name: "a redelivered event id is counted, not stored again", bearer: token, policy: governance.Allowed(), deliveries: 2, want: http.StatusAccepted, wantBody: `"duplicates":1`, wantStored: 1, wantAsked: []string{"org-sys " + hookID.String() + " 203.0.113.9", "org-sys " + hookID.String() + " 203.0.113.9"}},
		{name: "a valid token with a denying policy", bearer: token, policy: denied, deliveries: 1, want: http.StatusForbidden, wantAsked: []string{"org-sys " + hookID.String() + " 203.0.113.9"}},
		{name: "a valid token while the chain is unavailable", bearer: token, policy: governance.Unavailable(), deliveries: 1, want: http.StatusServiceUnavailable, wantAsked: []string{"org-sys " + hookID.String() + " 203.0.113.9"}},
		{name: "a valid token with no policy wired", bearer: token, unwired: true, deliveries: 1, want: http.StatusServiceUnavailable},
		{name: "a wrong token never reaches the policy", bearer: "other", policy: governance.Allowed(), deliveries: 1, want: http.StatusUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := &deliveryPolicy{decision: tt.policy}
			inserter := &onceInserter{stored: map[string]bool{}}
			m := &Module{
				orgID: "default", log: slog.New(slog.DiscardHandler), inserter: inserter, deliveries: noEcho{},
				reader: fakeSources{store.Source{ID: hookID, OrgID: "default", Connector: "c", Verification: store.Token, TokenSHA256: httpjson.TokenHash(token)}},
				parse: func(context.Context, string, []byte, map[string]string) ([]connectors.Event, error) {
					return []connectors.Event{{Type: "alert", SourceEventID: "evt-1"}}, nil
				},
			}
			if !tt.unwired {
				m.UseDeliveryPolicy(policy)
			}
			var rec *httptest.ResponseRecorder
			for range tt.deliveries {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/hooks/hook", strings.NewReader(`{}`))
				req.SetPathValue("path", "hook")
				req.RemoteAddr = "203.0.113.9:4711"
				req.Header.Set("Authorization", "Bearer "+tt.bearer)
				rec = httptest.NewRecorder()
				m.intake(rec, req)
			}
			body, _ := io.ReadAll(rec.Body)
			if rec.Code != tt.want || !strings.Contains(string(body), tt.wantBody) {
				t.Fatalf("status %d body %s, want %d containing %q", rec.Code, body, tt.want, tt.wantBody)
			}
			if len(inserter.stored) != tt.wantStored {
				t.Fatalf("events stored = %d, want %d", len(inserter.stored), tt.wantStored)
			}
			if !slices.Equal(policy.asked, tt.wantAsked) {
				t.Fatalf("delivery policy asked %v, want %v", policy.asked, tt.wantAsked)
			}
		})
	}
}

type taskSignalCall struct {
	orgID     string
	connector string
	key       string
	payload   jsontext.Value
}

// startRecorder is the run starter a trigger calls: it records the principal
// each start carried and answers with a fixed error.
type startRecorder struct {
	err         error
	principals  []governance.IdentityID
	taskSignals []taskSignalCall
}

func (s *startRecorder) Start(ctx context.Context, _ runs.StartRequest) (uuid.UUID, error) {
	p, _ := governance.PrincipalFromContext(ctx)
	s.principals = append(s.principals, p.IdentityID)
	return uuid.New(), s.err
}

func (*startRecorder) Cancel(context.Context, string, uuid.UUID) error { return nil }

func (s *startRecorder) SignalTask(_ context.Context, orgID, connector, key string, payload jsontext.Value) error {
	s.taskSignals = append(s.taskSignals, taskSignalCall{orgID: orgID, connector: connector, key: key, payload: payload})
	return s.err
}

func (*startRecorder) CheckTrigger(context.Context, string, uuid.UUID) error { return nil }

func (*startRecorder) CheckTriggerWithInputs(context.Context, string, uuid.UUID, ...string) error {
	return nil
}

func (*startRecorder) WorkflowInputs(context.Context, string, uuid.UUID) (map[string]runs.InputSpec, error) {
	return nil, nil
}

func (*startRecorder) WorkflowActionClasses(context.Context, string, uuid.UUID) ([]string, error) {
	return nil, nil
}

func (*startRecorder) WorkflowName(context.Context, string, uuid.UUID) (string, error) {
	return "triage", nil
}

// TestTriggersStartRunsAsTheWorkload guards that dispatching an event never
// starts a run without a principal: the workload principal acts, a policy
// refusal or a disabled workflow is final and records its own outcome, and a
// chain that can't decide fails the dispatch so the event stays queued instead
// of being dropped.
func TestTriggersStartRunsAsTheWorkload(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantOutcome string
		wantErr     error
	}{
		{name: "an allowed start"},
		{name: "a refused start is final", err: governance.ErrDenied, wantOutcome: store.OutcomeDenied},
		{name: "a disabled workflow is final", err: runs.ErrDisabled, wantOutcome: store.OutcomeDisabled},
		{name: "an undecidable start is retried", err: governance.ErrChainUnavailable, wantErr: governance.ErrChainUnavailable},
		{name: "another failure is retried", err: errors.New("database down"), wantErr: errors.New("database down")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			starts := &startRecorder{err: tt.err}
			m := &Module{runs: starts, log: slog.New(slog.DiscardHandler)}
			_, why, err := m.startRun(t.Context(), store.Event{ID: uuid.New(), OrgID: "default"}, store.Trigger{ID: uuid.New(), WorkflowID: uuid.New()}, nil)
			var outcome string
			if why != nil {
				outcome = why.outcome
			}
			if outcome != tt.wantOutcome {
				t.Fatalf("no-run outcome = %q, want %q", outcome, tt.wantOutcome)
			}
			if (err == nil) != (tt.wantErr == nil) || (tt.wantErr != nil && !strings.Contains(err.Error(), tt.wantErr.Error())) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if !slices.Equal(starts.principals, []governance.IdentityID{governance.WorkloadID}) {
				t.Fatalf("start acted as %v, want the workload principal", starts.principals)
			}
		})
	}
}

// TestTaskFinishedSignalsWaitingRun guards #173: a task.finished event routes
// its idempotency key and connector to SignalTask so the waiting run resumes,
// falls back to fields.key when link_key is absent, and ignores events without
// a key.
func TestTaskFinishedSignalsWaitingRun(t *testing.T) {
	srcID := uuid.New()
	tests := []struct {
		name      string
		linkKey   string
		fields    string
		wantCount int
		wantKey   string
	}{
		{
			name:      "link_key signals waiting run",
			linkKey:   "run-1:5",
			fields:    `{"task_id":10,"template_id":4,"status":"success","key":"run-1:5","output":"ok"}`,
			wantCount: 1,
			wantKey:   "run-1:5",
		},
		{
			name:      "falls back to fields.key when link_key is empty",
			fields:    `{"task_id":10,"template_id":4,"status":"error","key":"run-2:7","output":"fail"}`,
			wantCount: 1,
			wantKey:   "run-2:7",
		},
		{
			name:      "missing key is ignored cleanly",
			fields:    `{"task_id":10,"status":"success"}`,
			wantCount: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			starts := &startRecorder{}
			m := &Module{
				reader: connectorSource{src: store.Source{ID: srcID, Connector: "semaphore"}},
				runs:   starts,
				log:    slog.New(slog.DiscardHandler),
			}
			ev := store.Event{
				ID:                uuid.New(),
				OrgID:             "default",
				SourceID:          uuid.NullUUID{UUID: srcID, Valid: true},
				DeclaredEventType: taskFinishedType,
				LinkKey:           sql.NullString{String: tc.linkKey, Valid: tc.linkKey != ""},
				Fields:            jsontext.Value(tc.fields),
			}
			handled, err := m.dispatchBuiltin(t.Context(), nil, ev)
			if err != nil {
				t.Fatalf("dispatchBuiltin: %v", err)
			}
			if !handled {
				t.Fatal("dispatchBuiltin handled = false, want true")
			}
			if len(starts.taskSignals) != tc.wantCount {
				t.Fatalf("SignalTask calls = %d, want %d", len(starts.taskSignals), tc.wantCount)
			}
			if tc.wantCount == 1 {
				got := starts.taskSignals[0]
				if got.orgID != "default" || got.connector != "semaphore" || got.key != tc.wantKey || string(got.payload) != tc.fields {
					t.Fatalf("SignalTask call = %+v, want org=default connector=semaphore key=%q payload=%s", got, tc.wantKey, tc.fields)
				}
			}
		})
	}
}
