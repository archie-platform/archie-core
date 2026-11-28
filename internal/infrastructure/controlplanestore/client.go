package controlplanestore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"google.golang.org/grpc"

	pb "github.com/archie-platform/archie-core/internal/contracts/controlplane/v1"
	"github.com/archie-platform/archie-core/internal/domain/agent"
	"github.com/archie-platform/archie-core/internal/domain/applystatus"
	"github.com/archie-platform/archie-core/internal/domain/workflow"
	"github.com/archie-platform/archie-core/internal/infrastructure/controlplanerpc"
)

// Client reads and watches control-plane resources. It embeds the Messaging
// Service's client and adds resource-specific reads.
type Client struct {
	*controlplanerpc.Client
	rpc         pb.ControlPlaneServiceClient
	ApplyStatus *applystatus.Reporter
}

// NewRPCClient wraps an already-constructed generated client.
func NewRPCClient(client pb.ControlPlaneServiceClient) *Client {
	return &Client{Client: controlplanerpc.NewRPCClient(client), rpc: client}
}

// WorkflowDefinitionsClient reads and replaces the workflow-definitions
// resource, resolving step types against the given vocabulary.
type WorkflowDefinitionsClient struct {
	rpc         pb.ControlPlaneServiceClient
	steps       workflow.StepRegistry
	ApplyStatus *applystatus.Reporter
}

func NewWorkflowDefinitionsClient(client pb.ControlPlaneServiceClient, steps *workflow.Manager) (*WorkflowDefinitionsClient, error) {
	registry, err := stepRegistry(steps)
	if err != nil {
		return nil, err
	}
	return &WorkflowDefinitionsClient{rpc: client, steps: registry}, nil
}

func (c *Client) Catalog(ctx context.Context) ([]*pb.ResourceDescriptor, error) {
	response, err := c.rpc.Catalog(ctx, &pb.CatalogRequest{})
	if err != nil {
		return nil, controlplanerpc.ClientError(err)
	}
	return response.Resources, nil
}

func (c *WorkflowDefinitionsClient) WorkflowDefinitions(ctx context.Context) (workflow.WorkflowDefinitionCollection, int64, error) {
	response, err := c.rpc.Query(ctx, &pb.QueryRequest{Kind: WorkflowDefinitionsKind})
	if err != nil {
		c.ApplyStatus.Report(ctx, WorkflowDefinitionsKind, 0, err)
		return workflow.WorkflowDefinitionCollection{}, 0, controlplanerpc.ClientError(err)
	}
	definitions, err := workflow.DecodeDefinitionCollection(response.Resource.ValueJson, c.steps)
	c.ApplyStatus.Report(ctx, WorkflowDefinitionsKind, response.Resource.Version, err)
	return definitions, response.Resource.Version, err
}

// Keep reads the collection now and every interval after, so the apply status
// is reported without waiting for the first workflow to resolve.
func (c *WorkflowDefinitionsClient) Keep(ctx context.Context, interval time.Duration) {
	keepLoading(ctx, interval, func() { _, _, _ = c.WorkflowDefinitions(ctx) })
}

// ReplaceWorkflowDefinitions replaces the collection, keeping the previous
// value in history.
func (c *WorkflowDefinitionsClient) ReplaceWorkflowDefinitions(ctx context.Context, definitions workflow.WorkflowDefinitionCollection, expectedVersion int64, actor, source, requestID string) (int64, error) {
	value, err := encodeWorkflowDefinitions(definitions, c.steps)
	if err != nil {
		return 0, err
	}
	response, err := c.rpc.Command(ctx, &pb.CommandRequest{Kind: WorkflowDefinitionsKind, Command: "replace", ValueJson: value, ExpectedVersion: expectedVersion, Actor: actor, Source: source, RequestId: requestID})
	if err != nil {
		return 0, controlplanerpc.ClientError(err)
	}
	return response.Resource.Version, nil
}

func (c *Client) WorkflowExecutionSettings(ctx context.Context) (workflow.ExecutionSettings, int64, error) {
	response, err := c.rpc.Query(ctx, &pb.QueryRequest{Kind: WorkflowExecutionSettingsKind})
	if err != nil {
		return workflow.ExecutionSettings{}, 0, controlplanerpc.ClientError(err)
	}
	settings, err := decodeSettings(response.Resource.ValueJson)
	return settings, response.Resource.Version, err
}

func (c *Client) ReplaceWorkflowExecutionSettings(ctx context.Context, settings workflow.ExecutionSettings, expectedVersion int64, actor, source, requestID string) (int64, error) {
	if err := settings.Validate(); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	value, err := encodeSettings(settings)
	if err != nil {
		return 0, err
	}
	response, err := c.rpc.Command(ctx, &pb.CommandRequest{Kind: WorkflowExecutionSettingsKind, Command: "replace", ValueJson: value, ExpectedVersion: expectedVersion, Actor: actor, Source: source, RequestId: requestID})
	if err != nil {
		return 0, controlplanerpc.ClientError(err)
	}
	return response.Resource.Version, nil
}

func (c *Client) WatchWorkflowExecutionSettings(ctx context.Context, afterVersion int64) (<-chan AppliedSettings, error) {
	stream, err := c.rpc.Watch(ctx, &pb.WatchRequest{Kind: WorkflowExecutionSettingsKind, AfterVersion: afterVersion})
	if err != nil {
		return nil, controlplanerpc.ClientError(err)
	}
	return watchUpdates(ctx, stream,
		func(resource *pb.Resource) AppliedSettings {
			settings, err := decodeSettings(resource.ValueJson)
			return AppliedSettings{Settings: settings, Version: resource.Version, Err: err}
		},
		func(err error) AppliedSettings { return AppliedSettings{Err: err} }), nil
}

// AppliedResource is a watched resource's version, without its document.
type AppliedResource struct {
	Version int64
	Err     error
}

// WatchResource streams version updates for a resource kind without decoding
// documents.
func (c *Client) WatchResource(ctx context.Context, kind string, afterVersion int64) (<-chan AppliedResource, error) {
	stream, err := c.rpc.Watch(ctx, &pb.WatchRequest{Kind: kind, AfterVersion: afterVersion})
	if err != nil {
		return nil, controlplanerpc.ClientError(err)
	}
	return watchUpdates(ctx, stream,
		func(resource *pb.Resource) AppliedResource { return AppliedResource{Version: resource.Version} },
		func(err error) AppliedResource { return AppliedResource{Err: err} }), nil
}

type AppliedSettings struct {
	Settings workflow.ExecutionSettings
	Version  int64
	Err      error
}

func (c *Client) Soul(ctx context.Context) (agent.Soul, int64, error) {
	response, err := c.rpc.Query(ctx, &pb.QueryRequest{Kind: SoulKind})
	if err != nil {
		return agent.Soul{}, 0, controlplanerpc.ClientError(err)
	}
	soul, err := decodeSoul(response.Resource.ValueJson)
	return soul, response.Resource.Version, err
}

type AppliedSoul struct {
	Soul    agent.Soul
	Version int64
	Err     error
}

func (c *Client) WatchSoul(ctx context.Context, afterVersion int64) (<-chan AppliedSoul, error) {
	stream, err := c.rpc.Watch(ctx, &pb.WatchRequest{Kind: SoulKind, AfterVersion: afterVersion})
	if err != nil {
		return nil, controlplanerpc.ClientError(err)
	}
	return watchUpdates(ctx, stream,
		func(resource *pb.Resource) AppliedSoul {
			soul, err := decodeSoul(resource.ValueJson)
			return AppliedSoul{Soul: soul, Version: resource.Version, Err: err}
		},
		func(err error) AppliedSoul { return AppliedSoul{Err: err} }), nil
}

// watchUpdates turns one Watch stream into the channel a watch loop reads: every
// document the stream carries, decoded, and then a single update carrying the
// error that ended it -- unless the stream ended cleanly or the context did, in
// which case the channel just closes.
func watchUpdates[T any](
	ctx context.Context,
	stream grpc.ServerStreamingClient[pb.WatchResponse],
	update func(resource *pb.Resource) T,
	failed func(err error) T,
) <-chan T {
	out := make(chan T)
	go func() {
		defer close(out)
		for {
			response, err := stream.Recv()
			if err != nil {
				if !errors.Is(err, io.EOF) && ctx.Err() == nil {
					sendUpdate(ctx, out, failed(controlplanerpc.ClientError(err)))
				}
				return
			}
			if !sendUpdate(ctx, out, update(response.Resource)) {
				return
			}
		}
	}()
	return out
}

// sendUpdate sends update to out, returning false if ctx ends first.
func sendUpdate[T any](ctx context.Context, out chan<- T, update T) bool {
	select {
	case out <- update:
		return true
	case <-ctx.Done():
		return false
	}
}
