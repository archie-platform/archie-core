// Package issuerpc lets the Gateway's curators list and file issues through
// the daemon, which alone holds forge credentials.
package issuerpc

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/archie-platform/archie-core/internal/forge"
	"github.com/archie-platform/archie-core/internal/natsrpc"
)

const (
	listSubject   = "archie.gateway.issue-list"
	createSubject = "archie.gateway.issue-create"
)

type request struct {
	Owner  string   `json:"owner"`
	Repo   string   `json:"repo"`
	Title  string   `json:"title,omitempty"`
	Body   string   `json:"body,omitempty"`
	Labels []string `json:"labels,omitempty"`
}

type listResponse struct {
	natsrpc.Envelope
	Issues []forge.Issue `json:"issues,omitempty"`
}

type createResponse struct {
	natsrpc.Envelope
	Number int `json:"number,omitempty"`
}

// Server is the daemon side. Forge returns the forge of the repository's
// connection, refusing a repository the instance does not manage.
type Server struct {
	Forge func(ctx context.Context, owner, repo string) (forge.IssueForge, error)
	Log   *slog.Logger
}

// Register serves the issue subjects on nc.
func (s *Server) Register(ctx context.Context, nc *nats.Conn) (func(), error) {
	return natsrpc.RegisterAll(ctx, nc, []natsrpc.Registration{
		{Subject: listSubject, Handler: func(ctx context.Context, msg *nats.Msg) {
			var req request
			if err := json.Unmarshal(msg.Data, &req); err != nil {
				natsrpc.Respond(msg, s.Log, "issuerpc", listResponse{Envelope: natsrpc.NewEnvelope(err)})
				return
			}
			f, err := s.Forge(ctx, req.Owner, req.Repo)
			var issues []forge.Issue
			if err == nil {
				issues, err = f.IssuesWithLabel(ctx, req.Owner, req.Repo, "")
			}
			if err == nil {
				issues, err = forge.WriterIssues(ctx, s.Log, f, req.Owner, req.Repo, issues)
			}
			natsrpc.Respond(msg, s.Log, "issuerpc", listResponse{Envelope: natsrpc.NewEnvelope(err), Issues: issues})
		}},
		{Subject: createSubject, Handler: func(ctx context.Context, msg *nats.Msg) {
			var req request
			if err := json.Unmarshal(msg.Data, &req); err != nil {
				natsrpc.Respond(msg, s.Log, "issuerpc", createResponse{Envelope: natsrpc.NewEnvelope(err)})
				return
			}
			f, err := s.Forge(ctx, req.Owner, req.Repo)
			var number int
			if err == nil {
				number, err = f.CreateIssue(ctx, req.Owner, req.Repo, req.Title, req.Body, req.Labels)
			}
			natsrpc.Respond(msg, s.Log, "issuerpc", createResponse{Envelope: natsrpc.NewEnvelope(err), Number: number})
		}},
	})
}

// Client is the Gateway side.
type Client struct {
	Conn    *nats.Conn
	Timeout time.Duration
}

func (c Client) rpc() *natsrpc.Client { return &natsrpc.Client{Conn: c.Conn, Timeout: c.Timeout} }

// OpenIssues lists every open issue (not PR) of owner/repo.
func (c Client) OpenIssues(ctx context.Context, owner, repo string) ([]forge.Issue, error) {
	resp, err := natsrpc.Call[listResponse](ctx, c.rpc(), listSubject, request{Owner: owner, Repo: repo})
	if err != nil {
		return nil, err
	}
	if err := resp.Err(); err != nil {
		return nil, fmt.Errorf("list issues: %w", err)
	}
	return resp.Issues, nil
}

// CreateIssue files an issue and returns its number.
func (c Client) CreateIssue(ctx context.Context, owner, repo, title, body string, labels []string) (int, error) {
	resp, err := natsrpc.Call[createResponse](ctx, c.rpc(), createSubject, request{Owner: owner, Repo: repo, Title: title, Body: body, Labels: labels})
	if err != nil {
		return 0, err
	}
	if err := resp.Err(); err != nil {
		return 0, fmt.Errorf("create issue: %w", err)
	}
	return resp.Number, nil
}
