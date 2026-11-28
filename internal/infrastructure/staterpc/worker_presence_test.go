package staterpc

import (
	"testing"

	pb "github.com/archie-platform/archie-core/internal/contracts/state/v1"
)

func TestTaskGrantRejectsPutPresence(t *testing.T) {
	req := &pb.PutPresenceRequest{Presence: &pb.Presence{Service: "archie-agent", InstanceId: "7"}}
	if authorizesTaskScopedCall(pb.StatusService_PutPresence_FullMethodName, req, 7) {
		t.Fatal("task grant authorised PutPresence")
	}
}
