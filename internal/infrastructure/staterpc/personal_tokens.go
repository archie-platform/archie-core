package staterpc

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/archie-platform/archie-core/internal/contracts/state/v1"
	"github.com/archie-platform/archie-core/internal/domain/access"
	"github.com/archie-platform/archie-core/internal/domain/identity"
)

// tokenOwner is the identity a personal-token call acts for: the caller's
// principal, never a request field.
func (s *server) tokenOwner(ctx context.Context) (identity.IdentityID, error) {
	if s.deps.PersonalTokens == nil {
		return "", status.Error(codes.Unavailable, "personal tokens unavailable")
	}
	p, ok := access.PrincipalFromContext(ctx)
	if !ok || p.IdentityID == identity.SystemID {
		return "", s.identityStatus(ctx, fmt.Errorf("%w: personal tokens belong to a signed-in person", identity.ErrInvalid))
	}
	return p.IdentityID, nil
}

// tokenSubject validates a token ID: the hex SHA-256 the token binds as.
func tokenSubject(id string) (identity.Subject, error) {
	if raw, err := hex.DecodeString(id); err != nil || len(raw) != 32 {
		return identity.Subject{}, status.Error(codes.FailedPrecondition, "invalid token id")
	}
	return identity.Subject{Issuer: identity.PersonalTokenIssuer, Subject: id}, nil
}

// The action keeps request IDs distinct: identity_events.request_id is unique.
func tokenAudit(ctx context.Context, owner identity.IdentityID, action, id string) identity.Audit {
	return identity.Audit{ActorID: owner, Source: access.SourceFromContext(ctx), RequestID: "personal-token:" + action + ":" + id}
}

func (s *accountServer) AddPersonalToken(ctx context.Context, r *pb.AddPersonalTokenRequest) (*pb.AddPersonalTokenResponse, error) {
	owner, err := s.tokenOwner(ctx)
	if err != nil {
		return nil, err
	}
	subject, err := tokenSubject(r.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.deps.PersonalTokens.BindPersonalToken(ctx, owner, subject, r.GetName(), optionalTime(r.GetExpiresAt()), tokenAudit(ctx, owner, "add", r.GetId())); err != nil {
		return nil, s.identityStatus(ctx, err)
	}
	return &pb.AddPersonalTokenResponse{}, nil
}

func (s *accountServer) ListPersonalTokens(ctx context.Context, _ *pb.ListPersonalTokensRequest) (*pb.ListPersonalTokensResponse, error) {
	owner, err := s.tokenOwner(ctx)
	if err != nil {
		return nil, err
	}
	tokens, err := s.deps.PersonalTokens.SubjectsOf(ctx, owner, identity.PersonalTokenIssuer)
	if err != nil {
		return nil, s.identityStatus(ctx, err)
	}
	out := make([]*pb.PersonalToken, 0, len(tokens))
	for _, t := range tokens {
		out = append(out, &pb.PersonalToken{
			Id: t.ID, Name: t.Name, CreatedAt: timestamp(t.CreatedAt),
			ExpiresAt: optionalTimestamp(t.ExpiresAt), LastUsedAt: optionalTimestamp(t.LastUsedAt),
		})
	}
	return &pb.ListPersonalTokensResponse{Tokens: out}, nil
}

func (s *accountServer) RevokePersonalToken(ctx context.Context, r *pb.RevokePersonalTokenRequest) (*pb.RevokePersonalTokenResponse, error) {
	owner, err := s.tokenOwner(ctx)
	if err != nil {
		return nil, err
	}
	subject, err := tokenSubject(r.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.deps.PersonalTokens.UnbindSubject(ctx, owner, subject, tokenAudit(ctx, owner, "revoke", r.GetId())); err != nil {
		return nil, s.identityStatus(ctx, err)
	}
	return &pb.RevokePersonalTokenResponse{}, nil
}

// BindIdentityPersonalToken binds a token to a named non-user identity, the
// credential a service account acts with. The audit actor is the caller's
// principal, so the request never names who did it.
func (s *accountServer) BindIdentityPersonalToken(ctx context.Context, r *pb.BindIdentityPersonalTokenRequest) (*pb.BindIdentityPersonalTokenResponse, error) {
	if s.deps.PersonalTokens == nil {
		return nil, status.Error(codes.Unavailable, "personal tokens unavailable")
	}
	if s.deps.Identities == nil {
		return nil, status.Error(codes.Unavailable, "identity store unavailable")
	}
	caller, ok := access.PrincipalFromContext(ctx)
	if !ok || caller.IdentityID == "" {
		return nil, status.Error(codes.Unauthenticated, "binding an identity token requires a principal")
	}
	target, err := s.deps.Identities.Get(ctx, identity.IdentityID(r.GetIdentityId()))
	if err != nil {
		return nil, s.identityStatus(ctx, err)
	}
	if target.Kind == identity.KindUser {
		return nil, s.identityStatus(ctx, fmt.Errorf("%w: personal tokens belong to a signed-in person", identity.ErrInvalid))
	}
	if !target.CanAct() {
		return nil, s.identityStatus(ctx, fmt.Errorf("%w: identity is not active", identity.ErrIllegalTransition))
	}
	subject, err := tokenSubject(r.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.deps.PersonalTokens.BindPersonalToken(ctx, target.ID, subject, r.GetName(), optionalTime(r.GetExpiresAt()), tokenAudit(ctx, caller.IdentityID, "bind", r.GetId())); err != nil {
		return nil, s.identityStatus(ctx, err)
	}
	return &pb.BindIdentityPersonalTokenResponse{}, nil
}

func (c *Client) AddPersonalToken(ctx context.Context, subject identity.Subject, name string, expiresAt *time.Time) error {
	_, err := c.account.AddPersonalToken(ctx, &pb.AddPersonalTokenRequest{Id: subject.Subject, Name: name, ExpiresAt: optionalTimestamp(expiresAt)})
	return identityClientError(err)
}

func (c *Client) ListPersonalTokens(ctx context.Context) ([]identity.PersonalToken, error) {
	r, err := c.account.ListPersonalTokens(ctx, &pb.ListPersonalTokensRequest{})
	if err != nil {
		return nil, identityClientError(err)
	}
	out := make([]identity.PersonalToken, 0, len(r.GetTokens()))
	for _, t := range r.GetTokens() {
		out = append(out, identity.PersonalToken{
			ID: t.GetId(), Name: t.GetName(), CreatedAt: timeValue(t.GetCreatedAt()),
			ExpiresAt: optionalTime(t.GetExpiresAt()), LastUsedAt: optionalTime(t.GetLastUsedAt()),
		})
	}
	return out, nil
}

func (c *Client) RevokePersonalToken(ctx context.Context, id string) error {
	_, err := c.account.RevokePersonalToken(ctx, &pb.RevokePersonalTokenRequest{Id: id})
	return identityClientError(err)
}

// BindPersonalToken binds a token to a named identity rather than the caller's
// principal. The audit argument is accepted for the caller-side contract but
// never sent: the store attributes the bind to the caller's own principal, so
// a request cannot claim an actor.
func (c *Client) BindPersonalToken(ctx context.Context, id identity.IdentityID, subject identity.Subject, name string, expiresAt *time.Time, _ identity.Audit) error {
	_, err := c.account.BindIdentityPersonalToken(ctx, &pb.BindIdentityPersonalTokenRequest{IdentityId: string(id), Id: subject.Subject, Name: name, ExpiresAt: optionalTimestamp(expiresAt)})
	return identityClientError(err)
}

func optionalTimestamp(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func optionalTime(t *timestamppb.Timestamp) *time.Time {
	if t == nil {
		return nil
	}
	v := t.AsTime()
	return &v
}
