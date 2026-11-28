package audit

import (
	"slices"
	"testing"

	"github.com/archie-platform/archie-core/internal/events"
)

func TestPrunableEventKindAllowsOnlyObservability(t *testing.T) {
	tests := []struct {
		kind string
		want bool
	}{
		// The allowlist: high-volume observability only.
		{events.KindAgentTranscript, true},
		{events.KindStageStart, true},
		{events.KindAgentFinish, true},
		{events.KindToolCall, true},
		{events.KindLog, true},
		{events.KindTurnCompleted, true},
		{events.KindConfigCaptured, true},
		{events.KindCuratorRun, true},
		{events.KindCuratorAction, true},
		{events.KindCuratorError, true},
		{events.KindJobRun, true},
		{events.KindJobError, true},

		// Approvals and rejections.
		{events.KindOperatorApproved, false},
		{events.KindAgentApproved, false},
		{events.KindTaskApproved, false},
		{events.KindOperatorRejected, false},
		{events.KindAgentRejected, false},
		{events.KindTaskRejected, false},
		{events.KindPRRejected, false},
		{events.KindReviewApproved, false},
		// Retries.
		{events.KindTaskRetried, false},
		{events.KindStepRetried, false},
		// Cancellation, stop, abandonment and withdrawal.
		{events.KindTaskCancelled, false},
		{events.KindTaskStopped, false},
		{events.KindTaskAbandoned, false},
		{events.KindTaskWithdrawn, false},
		// Pull-request actions.
		{events.KindPRMerged, false},
		{events.KindPRClosed, false},
		{events.KindPRMergeRequested, false},
		// Delivery records.
		{events.KindDeliveryRecorded, false},
		// Binding and mapping changes.
		{events.KindBindingChanged, false},
		{events.KindMappingChanged, false},
		{events.KindBindingStarted, false},
		{"binding_dispatch_failure", false},
		// Alerts and update reports.
		{events.KindAlert, false},
		{events.KindUpdateReport, false},
		// Observability with a product read and no fallback: StageStats and
		// the task's captured-changes view.
		{events.KindStageFinish, false},
		{events.KindChangesCaptured, false},
		// Other lifecycle and operator actions stay too.
		{events.KindTaskQueued, false},
		{events.KindParked, false},
		{events.KindOutcome, false},
		{events.KindChatOutcome, false},
		{events.KindTaskDead, false},
		{events.KindOperatorRereviewed, false},
		{events.KindAgentRereviewed, false},
		{events.KindTaskRereviewed, false},
		{events.KindRemediationRound, false},
		{events.KindTaskArchiveRequested, false},
		{events.KindWorkRequestSubmitted, false},
		{events.KindWorkflowCallStarted, false},
		{events.KindIdentityStarted, false},
		{events.KindWorkflowCallFinished, false},

		// A kind nobody registered is not prunable either.
		{"unknown_kind", false},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			if got := PrunableEventKind(tt.kind); got != tt.want {
				t.Fatalf("PrunableEventKind(%q) = %v, want %v", tt.kind, got, tt.want)
			}
		})
	}

	for _, kind := range protectedEventKinds() {
		if slices.Contains(PrunableEventKinds(), kind) {
			t.Fatalf("protected kind %q is in the prunable allowlist", kind)
		}
	}
	if want := events.KindAgentTranscript; !slices.Contains(PrunableEventKinds(), want) {
		t.Fatalf("PrunableEventKinds() does not include %q", want)
	}
}
