package gatewayrpc

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/archie-platform/archie-core/internal/contracts/gateway/v1"
	"github.com/archie-platform/archie-core/internal/domain/access"
	"github.com/archie-platform/archie-core/internal/logging"
	"github.com/archie-platform/archie-core/internal/secret"
)

// Catalog supplies the process-owned runtime surfaces the dashboard reads over
// ChatService. A zero Catalogue answers empty lists and an Unavailable reload,
// which is the honest answer from a process that hosts none of them.
type Catalog struct {
	// CheckSecret reports whether ref resolves; an error means the engine
	// could not be asked, not that the key is missing.
	CheckSecret   func(secret.SecretRef) (bool, error)
	Logs          func(context.Context, string, logging.Query) (logging.Result, error)
	ReloadChannel func(context.Context, string) error
}

// CatalogClient is the subset of the Gateway client the dashboard's catalogue
// surfaces consume.
type CatalogClient interface {
	CheckSecret(context.Context, secret.SecretRef) (bool, error)
	ReloadChannel(ctx context.Context, id string) error
}

var _ CatalogClient = (*Client)(nil)

func (s *server) CheckSecret(ctx context.Context, r *pb.CheckSecretRequest) (*pb.CheckSecretResponse, error) {
	if p, ok := access.PrincipalFromContext(ctx); ok && !p.InstanceAdmin() {
		return nil, status.Error(codes.PermissionDenied, "instance administrator required")
	}
	if r.Engine == "" || r.Key == "" {
		return nil, status.Error(codes.InvalidArgument, "engine and key are required")
	}
	if s.catalog.CheckSecret == nil {
		return nil, status.Error(codes.Unavailable, "secret resolution unavailable")
	}
	resolved, err := s.catalog.CheckSecret(secret.SecretRef{Engine: r.Engine, Key: r.Key})
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &pb.CheckSecretResponse{Resolved: resolved}, nil
}

func (c *Client) CheckSecret(ctx context.Context, ref secret.SecretRef) (bool, error) {
	result, err := c.client.CheckSecret(ctx, &pb.CheckSecretRequest{Engine: ref.Engine, Key: ref.Key})
	if err != nil {
		return false, err
	}
	return result.Resolved, nil
}

func (s *server) ReloadChannel(ctx context.Context, r *pb.ReloadChannelRequest) (*pb.ReloadChannelResponse, error) {
	if s.catalog.ReloadChannel == nil {
		return nil, status.Error(codes.Unavailable, "this gateway hosts no channels")
	}
	if err := s.catalog.ReloadChannel(ctx, r.ChannelId); err != nil {
		return nil, err
	}
	return &pb.ReloadChannelResponse{}, nil
}

func (c *Client) ReloadChannel(ctx context.Context, id string) error {
	_, err := c.client.ReloadChannel(ctx, &pb.ReloadChannelRequest{ChannelId: id})
	return err
}
