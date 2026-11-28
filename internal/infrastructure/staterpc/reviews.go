package staterpc

import (
	"context"

	pb "github.com/archie-platform/archie-core/internal/contracts/state/v1"
)

type reviewServer struct {
	pb.UnimplementedReviewServiceServer
	*server
}

func (s *reviewServer) RespondReviewGate(ctx context.Context, r *pb.RespondReviewGateRequest) (*pb.RespondReviewGateResponse, error) {
	if err := s.deps.Tasks.RespondReviewGate(ctx, r.TaskId, r.FromStatus, r.Gate, r.Rereview, int(r.Cap)); err != nil {
		return nil, s.logErr(ctx, "RespondReviewGate", err)
	}
	return &pb.RespondReviewGateResponse{}, nil
}

func (s *reviewServer) BeginRemediation(ctx context.Context, r *pb.BeginRemediationRequest) (*pb.BeginRemediationResponse, error) {
	if err := s.deps.Tasks.BeginRemediation(ctx, r.TaskId, r.Payload); err != nil {
		return nil, s.logErr(ctx, "BeginRemediation", err)
	}
	return &pb.BeginRemediationResponse{}, nil
}

func (s *reviewServer) UpdateReviewPayload(ctx context.Context, r *pb.UpdateReviewPayloadRequest) (*pb.UpdateReviewPayloadResponse, error) {
	if err := s.deps.Tasks.UpdateReviewPayload(ctx, r.TaskId, r.Payload); err != nil {
		return nil, s.logErr(ctx, "UpdateReviewPayload", err)
	}
	return &pb.UpdateReviewPayloadResponse{}, nil
}

func (s *reviewServer) SetReviewCursors(ctx context.Context, r *pb.SetReviewCursorsRequest) (*pb.SetReviewCursorsResponse, error) {
	if err := s.deps.Tasks.SetReviewCursors(ctx, r.TaskId, r.ReviewCursor, r.CommentCursor); err != nil {
		return nil, s.logErr(ctx, "SetReviewCursors", err)
	}
	return &pb.SetReviewCursorsResponse{}, nil
}

// Queries

func (c *Client) RespondReviewGate(ctx context.Context, taskID int64, fromStatus, gate string, rereview bool, maxRounds int) error {
	_, err := c.review.RespondReviewGate(ctx, &pb.RespondReviewGateRequest{
		TaskId: taskID, FromStatus: fromStatus, Gate: gate, Rereview: rereview, Cap: int64(maxRounds),
	})
	return unmapError(err)
}

func (c *Client) BeginRemediation(ctx context.Context, taskID int64, payload string) error {
	_, err := c.review.BeginRemediation(ctx, &pb.BeginRemediationRequest{TaskId: taskID, Payload: payload})
	return unmapError(err)
}

func (c *Client) UpdateReviewPayload(ctx context.Context, taskID int64, payload string) error {
	_, err := c.review.UpdateReviewPayload(ctx, &pb.UpdateReviewPayloadRequest{TaskId: taskID, Payload: payload})
	return unmapError(err)
}

func (c *Client) SetReviewCursors(ctx context.Context, taskID, reviewCursor, commentCursor int64) error {
	_, err := c.review.SetReviewCursors(ctx, &pb.SetReviewCursorsRequest{TaskId: taskID, ReviewCursor: reviewCursor, CommentCursor: commentCursor})
	return unmapError(err)
}

// Queries
