package judgement

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"

	gpb "github.com/archie-platform/archie-core/internal/contracts/guard/v1"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
)

// fakeGuardClient answers Judge as a guard extension's client would.
type fakeGuardClient struct {
	resp *gpb.JudgeResponse
	err  error
	// hang blocks until the host's deadline ends the call.
	hang bool
}

func (*fakeGuardClient) Configure(context.Context, *gpb.ConfigureRequest, ...grpc.CallOption) (*gpb.ConfigureResponse, error) {
	return &gpb.ConfigureResponse{}, nil
}

func (*fakeGuardClient) Describe(context.Context, *gpb.DescribeRequest, ...grpc.CallOption) (*gpb.DescribeResponse, error) {
	return &gpb.DescribeResponse{}, nil
}

func (c *fakeGuardClient) Judge(ctx context.Context, _ *gpb.JudgeRequest, _ ...grpc.CallOption) (*gpb.JudgeResponse, error) {
	if c.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.resp, c.err
}

type extensions []*connectors.Guard

func (e extensions) Guards(context.Context) []*connectors.Guard { return e }

// TestGuardExtensionsDecideAtTheLowestCeiling guards the extension path of the
// weakest-link decision (spec section 5, R22): two guard extensions judging
// one action run it at the lower ceiling, a guard that errors, times out or
// answers without a ceiling holds it, an advisory verdict is recorded without
// setting the level, and every verdict names the package that answered.
func TestGuardExtensionsDecideAtTheLowestCeiling(t *testing.T) {
	answer := func(c gpb.Ceiling) *gpb.JudgeResponse {
		return &gpb.JudgeResponse{Ceiling: c, Findings: []*gpb.Finding{{Text: "seen", Evidence: "log", Strength: gpb.Strength_STRENGTH_STRONG}}}
	}
	guard := func(name string, advisory bool, c *fakeGuardClient) *connectors.Guard {
		return connectors.NewGuard(name, "1.0.0", "digest-"+name, advisory, nil, nil, c)
	}
	tests := []struct {
		name       string
		guards     []*connectors.Guard
		want       Level
		wantFailed string
	}{
		{
			name: "the lower of two ceilings wins",
			guards: []*connectors.Guard{
				guard("hours", false, &fakeGuardClient{resp: answer(gpb.Ceiling_CEILING_ACT_AND_TELL)}),
				guard("budget", false, &fakeGuardClient{resp: answer(gpb.Ceiling_CEILING_ESCALATE)}),
			},
			want: Escalate,
		},
		{
			name: "a failing guard holds the action",
			guards: []*connectors.Guard{
				guard("hours", false, &fakeGuardClient{resp: answer(gpb.Ceiling_CEILING_ACT_QUIETLY)}),
				guard("broken", false, &fakeGuardClient{err: errors.New("unavailable")}),
			},
			want: ProposeAndWait, wantFailed: "broken",
		},
		{
			name: "a guard that outlasts the deadline holds the action",
			guards: []*connectors.Guard{
				guard("hours", false, &fakeGuardClient{resp: answer(gpb.Ceiling_CEILING_ACT_QUIETLY)}),
				guard("slow", false, &fakeGuardClient{hang: true}),
			},
			want: ProposeAndWait, wantFailed: "slow",
		},
		{
			name: "a guard answering without a ceiling holds the action",
			guards: []*connectors.Guard{
				guard("hours", false, &fakeGuardClient{resp: answer(gpb.Ceiling_CEILING_ACT_QUIETLY)}),
				guard("partial", false, &fakeGuardClient{resp: &gpb.JudgeResponse{}}),
			},
			want: ProposeAndWait, wantFailed: "partial",
		},
		{
			name: "an advisory verdict sets no level",
			guards: []*connectors.Guard{
				guard("hours", false, &fakeGuardClient{resp: answer(gpb.Ceiling_CEILING_ACT_QUIETLY)}),
				guard("opinion", true, &fakeGuardClient{resp: answer(gpb.Ceiling_CEILING_NEVER)}),
			},
			want: ActQuietly,
		},
		{
			name: "a failing advisory guard sets no level",
			guards: []*connectors.Guard{
				guard("hours", false, &fakeGuardClient{resp: answer(gpb.Ceiling_CEILING_ACT_AND_TELL)}),
				guard("opinion", true, &fakeGuardClient{err: errors.New("unavailable")}),
			},
			want: ActAndTell, wantFailed: "opinion",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Module{timeout: 50 * time.Millisecond}
			m.UseExtensions(extensions(tt.guards))
			d := m.decide(t.Context(), Action{Connector: "c", Name: "delete"})
			if d.Level != tt.want {
				t.Fatalf("level = %s, want %s (verdicts %+v)", d.Level, tt.want, d.Verdicts)
			}
			if len(d.Verdicts) != len(tt.guards) {
				t.Fatalf("verdicts = %d, want one per guard", len(d.Verdicts))
			}
			for i, v := range d.Verdicts {
				if v.Guard != tt.guards[i].Name() || v.Digest != "digest-"+v.Guard || v.Version != "1.0.0" {
					t.Fatalf("verdict %d = %+v, want the guard's name, version and package digest", i, v)
				}
				if (v.Failed != "") != (v.Guard == tt.wantFailed) {
					t.Fatalf("verdict %q failed = %q, want failure only for %q", v.Guard, v.Failed, tt.wantFailed)
				}
				if v.Failed == "" && (len(v.Findings) != 1 || v.Findings[0].Strength != "strong" || v.Findings[0].Evidence != "log") {
					t.Fatalf("verdict %q lost its findings: %+v", v.Guard, v.Findings)
				}
			}
		})
	}
}

// recordedEvents collects audit events for a test.
type recordedEvents struct{ events []audit.Event }

func (r *recordedEvents) Record(_ context.Context, e audit.Event) error {
	r.events = append(r.events, e)
	return nil
}

// TestExtensionEvalsAreAuditedWithPackageDigest guards that every extension
// guard's verdict lands in the audit trail tied to the package digest that
// answered, with the standing it gave, and that compiled guards are not
// recorded as extension evaluations.
func TestExtensionEvalsAreAuditedWithPackageDigest(t *testing.T) {
	rec := &recordedEvents{}
	m := &Module{log: slog.New(slog.DiscardHandler), audit: rec}
	runID := uuid.New()
	d := Decision{
		RunID:  runID,
		Action: Action{Connector: "host", Name: "clean"},
		Verdicts: []Verdict{
			{Guard: "impact", Ceiling: ActQuietly, Digest: "compiled-digest"},
			{Guard: "hours", Version: "1.0.0", Digest: "sha256:aaa", Ceiling: Escalate, Judges: []JudgeRecord{{EvalDate: "2026-11-01"}}},
			{Guard: "broken", Version: "2.0", Digest: "sha256:bbb", Failed: "unavailable"},
			{Guard: "opinion", Version: "1.2", Digest: "sha256:ccc", Ceiling: ActQuietly, Advisory: true},
		},
	}
	m.auditExtensionEvals(t.Context(), d, 1)

	if len(rec.events) != 3 {
		t.Fatalf("audit events = %d, want one per extension verdict (3)", len(rec.events))
	}
	want := []struct {
		digest, outcome string
	}{
		{"sha256:aaa", "held"},
		{"sha256:bbb", "failed"},
		{"sha256:ccc", "allowed"},
	}
	for i, w := range want {
		e := rec.events[i]
		if e.Category != "extensions" || e.Action != "guard.evaluated" {
			t.Errorf("event %d = %s/%s, want extensions/guard.evaluated", i, e.Category, e.Action)
		}
		if e.ResourceKind != "guard_package" || e.ResourceID != w.digest {
			t.Errorf("event %d resource = %s/%s, want guard_package/%s", i, e.ResourceKind, e.ResourceID, w.digest)
		}
		if e.Outcome != w.outcome {
			t.Errorf("event %d outcome = %s, want %s", i, e.Outcome, w.outcome)
		}
		if e.ActorID != string(governance.SystemID) {
			t.Errorf("event %d actor = %s, want the system identity", i, e.ActorID)
		}
	}
}
