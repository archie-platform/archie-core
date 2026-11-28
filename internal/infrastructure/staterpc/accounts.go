package staterpc

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/archie-platform/archie-core/internal/contracts/state/v1"
	"github.com/archie-platform/archie-core/internal/domain/access"
	"github.com/archie-platform/archie-core/internal/domain/identity"
	infraaccess "github.com/archie-platform/archie-core/internal/infrastructure/access"
)

func (s *server) accountStatus(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, identity.ErrSetupComplete):
		return status.Error(codes.AlreadyExists, identity.ErrSetupComplete.Error())
	case errors.Is(err, identity.ErrCredentialRejected):
		return status.Error(codes.Unauthenticated, "credentials not accepted")
	default:
		return s.identityStatus(ctx, err)
	}
}

func accountClientError(err error) error {
	switch status.Code(err) {
	case codes.AlreadyExists:
		return identity.ErrSetupComplete
	case codes.Unauthenticated:
		return identity.ErrCredentialRejected
	default:
		return identityClientError(err)
	}
}

func (s *server) accountStore() (identity.Accounts, error) {
	if s.deps.Accounts == nil {
		return nil, status.Error(codes.Unavailable, "accounts unavailable")
	}
	return s.deps.Accounts, nil
}

func (s *accountServer) AccountSetup(ctx context.Context, _ *pb.AccountSetupRequest) (*pb.AccountSetupResponse, error) {
	store, err := s.accountStore()
	if err != nil {
		return nil, err
	}
	required, err := store.AccountSetupRequired(ctx)
	return &pb.AccountSetupResponse{Required: required}, s.accountStatus(ctx, err)
}

func (s *accountServer) RegisterAccount(ctx context.Context, r *pb.RegisterAccountRequest) (*pb.RegisterAccountResponse, error) {
	store, err := s.accountStore()
	if err != nil {
		return nil, err
	}
	if !r.Bootstrap {
		if err := s.authorizeAccountManagement(ctx); err != nil {
			return nil, err
		}
	}
	value, err := store.RegisterAccount(ctx, identity.AccountRegistration{Email: r.Email, DisplayName: r.DisplayName, Password: r.Password, Role: r.Role, OrganisationName: r.OrganisationName, WorkspaceName: r.WorkspaceName, PublicURL: r.PublicUrl}, r.Bootstrap)
	if err != nil {
		return nil, s.accountStatus(ctx, err)
	}
	return &pb.RegisterAccountResponse{Identity: identityProto(value)}, nil
}

func (s *accountServer) SignInAccount(ctx context.Context, r *pb.SignInAccountRequest) (*pb.SignInAccountResponse, error) {
	store, err := s.accountStore()
	if err != nil {
		return nil, err
	}
	value, err := store.SignInAccount(ctx, r.Email, r.Password)
	if err != nil {
		return nil, s.accountStatus(ctx, err)
	}
	return &pb.SignInAccountResponse{Identity: identityProto(value.Identity), Token: value.Token, ExpiresAt: timestamp(value.Expires)}, nil
}

func (s *accountServer) ResolveAccountSession(ctx context.Context, r *pb.ResolveAccountSessionRequest) (*pb.ResolveAccountSessionResponse, error) {
	store, err := s.accountStore()
	if err != nil {
		return nil, err
	}
	value, err := store.ResolveAccountSession(ctx, r.Token)
	if err != nil {
		return nil, s.accountStatus(ctx, err)
	}
	return &pb.ResolveAccountSessionResponse{Identity: identityProto(value)}, nil
}

func (s *accountServer) SignOutAccount(ctx context.Context, r *pb.SignOutAccountRequest) (*pb.SignOutAccountResponse, error) {
	store, err := s.accountStore()
	if err != nil {
		return nil, err
	}
	return &pb.SignOutAccountResponse{}, s.accountStatus(ctx, store.SignOutAccount(ctx, r.Token))
}

func (s *accountServer) ChangeAccountPassword(ctx context.Context, r *pb.ChangeAccountPasswordRequest) (*pb.ChangeAccountPasswordResponse, error) {
	store, err := s.accountStore()
	if err != nil {
		return nil, err
	}
	return &pb.ChangeAccountPasswordResponse{}, s.accountStatus(ctx, store.ChangeAccountPassword(ctx, r.CurrentPassword, r.NewPassword))
}

func (c *Client) AccountSetupRequired(ctx context.Context) (bool, error) {
	r, err := c.account.AccountSetup(ctx, &pb.AccountSetupRequest{})
	return r.GetRequired(), accountClientError(err)
}

func (c *Client) RegisterAccount(ctx context.Context, r identity.AccountRegistration, bootstrap bool) (identity.Identity, error) {
	out, err := c.account.RegisterAccount(ctx, &pb.RegisterAccountRequest{Email: r.Email, DisplayName: r.DisplayName, Password: r.Password, Role: r.Role, Bootstrap: bootstrap, OrganisationName: r.OrganisationName, WorkspaceName: r.WorkspaceName, PublicUrl: r.PublicURL})
	if err != nil {
		return identity.Identity{}, accountClientError(err)
	}
	return identityValue(out.Identity), nil
}

func (c *Client) SignInAccount(ctx context.Context, email, password string) (identity.AccountSession, error) {
	r, err := c.account.SignInAccount(ctx, &pb.SignInAccountRequest{Email: email, Password: password})
	if err != nil {
		return identity.AccountSession{}, accountClientError(err)
	}
	return identity.AccountSession{Identity: identityValue(r.Identity), Token: r.Token, Expires: timeValue(r.ExpiresAt)}, nil
}

func (c *Client) ResolveAccountSession(ctx context.Context, token string) (identity.Identity, error) {
	r, err := c.account.ResolveAccountSession(ctx, &pb.ResolveAccountSessionRequest{Token: token})
	if err != nil {
		return identity.Identity{}, accountClientError(err)
	}
	return identityValue(r.Identity), nil
}

func (c *Client) SignOutAccount(ctx context.Context, token string) error {
	_, err := c.account.SignOutAccount(ctx, &pb.SignOutAccountRequest{Token: token})
	return accountClientError(err)
}

func (c *Client) ChangeAccountPassword(ctx context.Context, current, next string) error {
	_, err := c.account.ChangeAccountPassword(ctx, &pb.ChangeAccountPasswordRequest{CurrentPassword: current, NewPassword: next})
	return accountClientError(err)
}

func (s *server) authorizeAccountManagement(ctx context.Context) error {
	p, ok := access.PrincipalFromContext(ctx)
	if !ok {
		return status.Error(codes.PermissionDenied, "account management requires a principal")
	}
	if s.deps.Policies == nil {
		return status.Error(codes.Unavailable, "access policies unavailable")
	}
	policies, err := s.deps.Policies.ListPolicies(access.WithoutPrincipal(ctx))
	if err != nil {
		return status.Error(codes.Unavailable, "access policies unavailable")
	}
	decision := infraaccess.New(policies).Authorize(ctx, p, access.ActionManageMembers, access.Resource{Kind: access.KindMember, Org: p.Org}, access.Context{})
	if !decision.Allowed {
		return status.Error(codes.PermissionDenied, "account management refused")
	}
	return nil
}

type accountServer struct {
	pb.UnimplementedAccountServiceServer
	*server
}
