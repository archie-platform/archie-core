// Audit: the client half of the org-scoped feed RPCs.
package staterpc

import (
	"context"

	pb "github.com/archie-platform/archie-core/internal/contracts/state/v1"
	"github.com/archie-platform/archie-core/internal/domain/audit"
)

var _ audit.Store = (*Client)(nil)

func (c *Client) ListAudit(ctx context.Context, filter audit.Filter, cursor audit.Cursor, limit int) (audit.Page, error) {
	rawCursor := ""
	if !cursor.IsZero() {
		rawCursor = cursor.Encode()
	}
	response, err := c.audit.ListAudit(ctx, &pb.ListAuditRequest{
		Filter: auditFilterProto(filter),
		Cursor: rawCursor,
		Limit:  int32(limit),
	})
	if err != nil {
		return audit.Page{}, unmapError(err)
	}
	return audit.Page{
		Entries:    mapValues(response.GetEntries(), auditEntryValue),
		NextCursor: response.GetNextCursor(),
		HasMore:    response.GetHasMore(),
	}, nil
}

func (c *Client) AuditHead(ctx context.Context) (string, error) {
	response, err := c.audit.GetAuditHead(ctx, &pb.GetAuditHeadRequest{})
	if err != nil {
		return "", unmapError(err)
	}
	return response.GetToken(), nil
}

func (c *Client) CountAudit(ctx context.Context, filter audit.Filter) (int64, error) {
	response, err := c.audit.CountAudit(ctx, &pb.CountAuditRequest{Filter: auditFilterProto(filter)})
	if err != nil {
		return 0, unmapError(err)
	}
	return response.GetCount(), nil
}

func (c *Client) RecordAuditExport(ctx context.Context, format, filterHash string, rows int64) error {
	_, err := c.audit.RecordAuditExport(ctx, &pb.RecordAuditExportRequest{
		Format: format, FiltersHash: filterHash, Rows: rows,
	})
	return unmapError(err)
}
