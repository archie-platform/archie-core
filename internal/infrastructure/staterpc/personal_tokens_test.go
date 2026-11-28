package staterpc

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/archie-platform/archie-core/internal/contracts/state/v1"
	"github.com/archie-platform/archie-core/internal/domain/access"
	"github.com/archie-platform/archie-core/internal/domain/identity"
)

type tokenCalls struct {
	identity.PersonalTokenStore
	owner identity.IdentityID
}

func (t *tokenCalls) BindPersonalToken(_ context.Context, id identity.IdentityID, _ identity.Subject, _ string, _ *time.Time, _ identity.Audit) error {
	t.owner = id
	return nil
}

// TestPersonalTokenOwner pins that a token binds to the caller's own
// principal and that a call with no signed-in person is refused.
func TestPersonalTokenOwner(t *testing.T) {
	id := strings.Repeat("ab", 32)
	tests := []struct {
		name      string
		principal *access.Principal
		wantOwner identity.IdentityID
	}{
		{"signed-in person owns the token", &access.Principal{IdentityID: "alice"}, "alice"},
		{"no principal is refused", nil, ""},
		{"shared token owner is refused", &access.Principal{IdentityID: identity.SystemID}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &tokenCalls{}
			s := &accountServer{server: &server{deps: Deps{PersonalTokens: store}}}
			ctx := context.Background()
			if tt.principal != nil {
				ctx = access.WithPrincipal(ctx, *tt.principal)
			}
			_, err := s.AddPersonalToken(ctx, &pb.AddPersonalTokenRequest{Id: id})
			if (err == nil) != (tt.wantOwner != "") || store.owner != tt.wantOwner {
				t.Fatalf("err %v, bound to %q, want %q", err, store.owner, tt.wantOwner)
			}
		})
	}
}

type bindCalls struct {
	identity.PersonalTokenStore
	bound   bool
	id      identity.IdentityID
	subject identity.Subject
	name    string
	expires *time.Time
	audit   identity.Audit
}

func (b *bindCalls) BindPersonalToken(_ context.Context, id identity.IdentityID, subject identity.Subject, name string, expiresAt *time.Time, audit identity.Audit) error {
	b.bound, b.id, b.subject, b.name, b.expires, b.audit = true, id, subject, name, expiresAt, audit
	return nil
}

type bindIdentityRepo struct {
	identity.Repository
	values map[identity.IdentityID]identity.Identity
}

func (r bindIdentityRepo) Get(_ context.Context, id identity.IdentityID) (identity.Identity, error) {
	if value, ok := r.values[id]; ok {
		return value, nil
	}
	return identity.Identity{}, identity.ErrNotFound
}

// TestBindIdentityPersonalToken pins the named-identity bind: a service
// account gets the token with the caller as audit actor, while a user target,
// an unknown or inactive identity, a malformed token id and a caller with no
// principal are all refused without binding.
func TestBindIdentityPersonalToken(t *testing.T) {
	id := strings.Repeat("ab", 32)
	sa := identity.Identity{ID: "sa1", Kind: identity.KindServiceAccount, DisplayName: "Canary", Lifecycle: identity.LifecycleActive}
	user := identity.Identity{ID: "u1", Kind: identity.KindUser, DisplayName: "Alice", Lifecycle: identity.LifecycleActive}
	suspended := identity.Identity{ID: "sa2", Kind: identity.KindBot, DisplayName: "Old", Lifecycle: identity.LifecycleSuspended}
	repo := bindIdentityRepo{values: map[identity.IdentityID]identity.Identity{sa.ID: sa, user.ID: user, suspended.ID: suspended}}
	tests := []struct {
		name        string
		target      identity.IdentityID
		tokenID     string
		noPrincipal bool
		wantCode    codes.Code
		wantBound   bool
	}{
		{"service account binds with the caller as actor", sa.ID, id, false, codes.OK, true},
		{"user target is refused", user.ID, id, false, codes.FailedPrecondition, false},
		{"unknown identity is refused", "nope", id, false, codes.NotFound, false},
		{"inactive identity is refused", suspended.ID, id, false, codes.FailedPrecondition, false},
		{"malformed token id is refused", sa.ID, "not-hex", false, codes.FailedPrecondition, false},
		{"no principal is refused", sa.ID, id, true, codes.Unauthenticated, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &bindCalls{}
			s := &accountServer{server: &server{deps: Deps{PersonalTokens: store, Identities: repo}}}
			ctx := context.Background()
			if !tt.noPrincipal {
				ctx = access.WithPrincipal(ctx, access.Principal{IdentityID: "alice"})
			}
			expires := time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Second)
			_, err := s.BindIdentityPersonalToken(ctx, &pb.BindIdentityPersonalTokenRequest{IdentityId: string(tt.target), Id: tt.tokenID, Name: "ci", ExpiresAt: timestamppb.New(expires)})
			if got := status.Code(err); got != tt.wantCode {
				t.Fatalf("code=%v want=%v err=%v", got, tt.wantCode, err)
			}
			if store.bound != tt.wantBound {
				t.Fatalf("bound=%v want=%v", store.bound, tt.wantBound)
			}
			if !tt.wantBound {
				return
			}
			wantSubject := identity.Subject{Issuer: identity.PersonalTokenIssuer, Subject: id}
			if store.id != sa.ID || store.name != "ci" || store.subject != wantSubject {
				t.Fatalf("bind id=%q name=%q subject=%+v, want %q %q %+v", store.id, store.name, store.subject, sa.ID, "ci", wantSubject)
			}
			if store.expires == nil || !store.expires.Equal(expires) {
				t.Fatalf("expires=%v want %v", store.expires, expires)
			}
			if store.audit.ActorID != "alice" || store.audit.RequestID != "personal-token:bind:"+id {
				t.Fatalf("audit=%+v, want actor alice request personal-token:bind:<id>", store.audit)
			}
		})
	}
}
