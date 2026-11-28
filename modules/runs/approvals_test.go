package runs

import (
	"testing"

	"github.com/archie-platform/archie-core/modules/judgement"
)

// TestHeldByJudgementAsksOncePerAction guards against asking a person twice: an
// agent that proposes the same action more than once gets one request, an
// action that runs unattended is not put to them, and a refusal is not offered
// either.
func TestHeldByJudgementAsksOncePerAction(t *testing.T) {
	decided := func(level judgement.Level, digest string) judgement.Decision {
		return judgement.Decision{Level: level, Action: judgement.Action{Digest: digest}}
	}
	tests := []struct {
		name  string
		in    []judgement.Decision
		wantN int
	}{
		{name: "nothing proposed asks nothing", in: nil, wantN: 0},
		{name: "a held action is asked about", in: []judgement.Decision{decided(judgement.ProposeAndWait, "a")}, wantN: 1},
		{name: "the same action twice is asked about once", in: []judgement.Decision{
			decided(judgement.ProposeAndWait, "a"), decided(judgement.ProposeAndWait, "a"),
		}, wantN: 1},
		{name: "two different actions are both asked about", in: []judgement.Decision{
			decided(judgement.ProposeAndWait, "a"), decided(judgement.Escalate, "b"),
		}, wantN: 2},
		{name: "an action that runs unattended is not asked about", in: []judgement.Decision{
			decided(judgement.ActAndTell, "a"),
		}, wantN: 0},
		{name: "a refused action is not asked about", in: []judgement.Decision{decided(judgement.Never, "a")}, wantN: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := len(heldByJudgement(tt.in)); got != tt.wantN {
				t.Fatalf("asked about %d actions, want %d", got, tt.wantN)
			}
		})
	}
}
