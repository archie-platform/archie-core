package staterpc

import (
	"context"

	pb "github.com/archie-platform/archie-core/internal/contracts/state/v1"
	"github.com/archie-platform/archie-core/internal/domain/source"
	"github.com/archie-platform/archie-core/internal/domain/storecontract"
)

type sourceServer struct {
	pb.UnimplementedSourceServiceServer
	*server
}

func (s *server) sources() (storecontract.SourceStore, error) {
	if s.deps.Sources == nil {
		return nil, errSourceUnavailable
	}
	return s.deps.Sources, nil
}

func (s *sourceServer) InsertSource(ctx context.Context, r *pb.InsertSourceRequest) (*pb.InsertSourceResponse, error) {
	ss, err := s.sources()
	if err != nil {
		return nil, err
	}
	if err := ss.InsertSource(ctx, sourceValue(r.Source)); err != nil {
		return nil, s.logErr(ctx, "InsertSource", err)
	}
	return &pb.InsertSourceResponse{}, nil
}

func (s *sourceServer) GetSource(ctx context.Context, r *pb.GetSourceRequest) (*pb.GetSourceResponse, error) {
	ss, err := s.sources()
	if err != nil {
		return nil, err
	}
	src, err := ss.GetSource(ctx, r.Path)
	if err != nil {
		return nil, s.logErr(ctx, "GetSource", err)
	}
	if src == nil {
		return &pb.GetSourceResponse{}, nil
	}
	return &pb.GetSourceResponse{Source: sourceProto(*src), Found: true}, nil
}

func (s *sourceServer) ListSources(ctx context.Context, _ *pb.ListSourcesRequest) (*pb.ListSourcesResponse, error) {
	ss, err := s.sources()
	if err != nil {
		return nil, err
	}
	list, err := ss.ListSources(ctx)
	if err != nil {
		return nil, s.logErr(ctx, "ListSources", err)
	}
	return &pb.ListSourcesResponse{Sources: mapValues(list, sourceProto)}, nil
}

func (s *sourceServer) SetSourceSigning(ctx context.Context, r *pb.SetSourceSigningRequest) (*pb.SetSourceSigningResponse, error) {
	ss, err := s.sources()
	if err != nil {
		return nil, err
	}
	if err := ss.SetSourceSigning(ctx, r.Path, source.Signing(r.From), source.Signing(r.To)); err != nil {
		return nil, s.logErr(ctx, "SetSourceSigning", err)
	}
	return &pb.SetSourceSigningResponse{}, nil
}

func (s *sourceServer) SetSourceSecret(ctx context.Context, r *pb.SetSourceSecretRequest) (*pb.SetSourceSecretResponse, error) {
	ss, err := s.sources()
	if err != nil {
		return nil, err
	}
	if err := ss.SetSourceSecret(ctx, r.Path, r.Secret); err != nil {
		return nil, s.logErr(ctx, "SetSourceSecret", err)
	}
	return &pb.SetSourceSecretResponse{}, nil
}

func (s *sourceServer) SetSourceName(ctx context.Context, r *pb.SetSourceNameRequest) (*pb.SetSourceNameResponse, error) {
	ss, err := s.sources()
	if err != nil {
		return nil, err
	}
	if err := ss.SetSourceName(ctx, r.Path, r.Name); err != nil {
		return nil, s.logErr(ctx, "SetSourceName", err)
	}
	return &pb.SetSourceNameResponse{}, nil
}

func (s *sourceServer) SetSourceDeliveryHeader(ctx context.Context, r *pb.SetSourceDeliveryHeaderRequest) (*pb.SetSourceDeliveryHeaderResponse, error) {
	ss, err := s.sources()
	if err != nil {
		return nil, err
	}
	if err := ss.SetSourceDeliveryHeader(ctx, r.Path, r.Header); err != nil {
		return nil, s.logErr(ctx, "SetSourceDeliveryHeader", err)
	}
	return &pb.SetSourceDeliveryHeaderResponse{}, nil
}

func (s *sourceServer) DeleteSource(ctx context.Context, r *pb.DeleteSourceRequest) (*pb.DeleteSourceResponse, error) {
	ss, err := s.sources()
	if err != nil {
		return nil, err
	}
	if err := ss.DeleteSource(ctx, r.Path); err != nil {
		return nil, s.logErr(ctx, "DeleteSource", err)
	}
	return &pb.DeleteSourceResponse{}, nil
}

// Dispatch

func (c *Client) InsertSource(ctx context.Context, s source.Source) error {
	_, err := c.source.InsertSource(ctx, &pb.InsertSourceRequest{Source: sourceProto(s)})
	return unmapError(err)
}

func (c *Client) GetSource(ctx context.Context, path string) (*source.Source, error) {
	r, err := c.source.GetSource(ctx, &pb.GetSourceRequest{Path: path})
	if err != nil {
		return nil, unmapError(err)
	}
	if !r.Found {
		return nil, nil
	}
	v := sourceValue(r.Source)
	return &v, nil
}

func (c *Client) ListSources(ctx context.Context) ([]source.Source, error) {
	r, err := c.source.ListSources(ctx, &pb.ListSourcesRequest{})
	if err != nil {
		return nil, unmapError(err)
	}
	return mapValues(r.Sources, sourceValue), nil
}

func (c *Client) SetSourceSigning(ctx context.Context, path string, from, to source.Signing) error {
	_, err := c.source.SetSourceSigning(ctx, &pb.SetSourceSigningRequest{Path: path, From: string(from), To: string(to)})
	return unmapError(err)
}

func (c *Client) SetSourceName(ctx context.Context, path, name string) error {
	_, err := c.source.SetSourceName(ctx, &pb.SetSourceNameRequest{Path: path, Name: name})
	return unmapError(err)
}

func (c *Client) SetSourceDeliveryHeader(ctx context.Context, path, header string) error {
	_, err := c.source.SetSourceDeliveryHeader(ctx, &pb.SetSourceDeliveryHeaderRequest{Path: path, Header: header})
	return unmapError(err)
}

func (c *Client) DeleteSource(ctx context.Context, path string) error {
	_, err := c.source.DeleteSource(ctx, &pb.DeleteSourceRequest{Path: path})
	return unmapError(err)
}

func (c *Client) SetSourceSecret(ctx context.Context, path, secret string) error {
	_, err := c.source.SetSourceSecret(ctx, &pb.SetSourceSecretRequest{Path: path, Secret: secret})
	return unmapError(err)
}

// Dispatch
