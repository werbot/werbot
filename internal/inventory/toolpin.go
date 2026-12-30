package inventory

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Statuses of a tool pin: a gateway serves a tool only while it is approved
// and the upstream's hash equals the pinned one.
const (
	PinApproved = "approved"
	PinBlocked  = "blocked"
)

// ToolReport is one tool an mcp server lists, as the gateway reports it:
// Hash is its SHA-256 over description, schema and trusted annotations.
type ToolReport struct {
	Name         string
	Hash         []byte
	Description  string
	InputSchema  json.RawMessage
	ReadOnlyHint bool
}

// ToolPin is the pinned version of a tool of an mcp resource.
type ToolPin struct {
	ResourceID                uuid.UUID
	Tool, Status, Description string
	Hash                      []byte
	InputSchema               json.RawMessage
	ReadOnlyHint              bool
	FirstSeenAt               time.Time
	ChangedAt, DecidedAt      *time.Time
	DecidedBy                 *uuid.UUID
}

// ReportMCPTools pins the tools that the mcp resource resourceID of pool
// gatewayID lists (TOFU, like PinHostKey): a new tool is pinned approved, the
// same hash keeps its pin, another hash blocks the tool until an admin
// decides and is audited as mcp.tool.changed, marked with support, the request of
// the support access whose session listed the tools (nil: none). Tools the report leaves out
// keep their pins; a report naming a tool twice is refused. It returns the
// pins of the reported tools. Reports of one resource run one at a time under
// its row lock.
func (s *Service) ReportMCPTools(ctx context.Context, orgID, gatewayID, resourceID uuid.UUID, tools []ToolReport, support *uuid.UUID) ([]ToolPin, error) {
	if duplicateName(tools) {
		return nil, invalid("duplicate tool name")
	}
	out := make([]ToolPin, 0, len(tools))
	err := s.tx(ctx, orgID, func(st *dbq.Queries, tx pgx.Tx) error {
		cur, err := lockToolPins(ctx, st, orgID, gatewayID, resourceID)
		if err != nil {
			return err
		}
		for _, t := range tools {
			p, err := reportTool(ctx, st, tx, orgID, resourceID, cur, t, support)
			if err != nil {
				return err
			}
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// duplicateName reports whether tools name one tool more than once.
func duplicateName(tools []ToolReport) bool {
	seen := make(map[string]bool, len(tools))
	for _, t := range tools {
		if seen[t.Name] {
			return true
		}
		seen[t.Name] = true
	}
	return false
}

// lockToolPins locks the resource of a report, which must be an mcp resource
// of the organization served by gatewayID, and reads its pins.
func lockToolPins(ctx context.Context, st *dbq.Queries, orgID, gatewayID, resourceID uuid.UUID) (map[string]dbq.ResourceToolPinsRow, error) {
	typ, err := st.LockReportedResource(ctx, dbq.LockReportedResourceParams{ID: resourceID, OrgID: orgID, GatewayID: &gatewayID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && typ != mcp.TypeName {
		return nil, fmt.Errorf("%w: not an mcp resource of this gateway", apperr.ErrPermissionDenied)
	}
	if err != nil {
		return nil, err
	}
	rows, err := st.ResourceToolPins(ctx, dbq.ResourceToolPinsParams{ResourceID: resourceID, OrgID: orgID})
	cur := make(map[string]dbq.ResourceToolPinsRow, len(rows))
	for _, r := range rows {
		cur[r.Tool] = r
	}
	return cur, err
}

// reportTool pins one reported tool against its stored pin in cur.
func reportTool(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID, resourceID uuid.UUID, cur map[string]dbq.ResourceToolPinsRow, t ToolReport, support *uuid.UUID) (ToolPin, error) {
	pin := ToolPin{ResourceID: resourceID, Tool: t.Name, Hash: t.Hash, Status: PinApproved}
	old, ok := cur[t.Name]
	switch {
	case !ok:
		return pin, st.InsertToolPin(ctx, dbq.InsertToolPinParams{OrgID: orgID, ResourceID: resourceID, Tool: t.Name, Hash: t.Hash,
			Description: t.Description, InputSchema: t.InputSchema, ReadOnlyHint: t.ReadOnlyHint})
	case bytes.Equal(old.Hash, t.Hash):
		pin.Status = old.Status
		return pin, nil
	}
	pin.Status = PinBlocked
	if err := st.BlockChangedToolPin(ctx, dbq.BlockChangedToolPinParams{OrgID: orgID, ResourceID: resourceID, Tool: t.Name, Hash: t.Hash,
		Description: t.Description, InputSchema: t.InputSchema, ReadOnlyHint: t.ReadOnlyHint}); err != nil {
		return ToolPin{}, err
	}
	return pin, auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "gateway", Action: "mcp.tool.changed",
		TargetType: "resource", TargetID: resourceID.String(), SupportRequestID: support,
		Data: map[string]any{"tool": t.Name, "old_hash": hex.EncodeToString(old.Hash), "new_hash": hex.EncodeToString(t.Hash)}})
}

// ListToolPins returns the pins of a resource of the organization by tool.
func (s *Service) ListToolPins(ctx context.Context, orgID, resourceID uuid.UUID) ([]ToolPin, error) {
	var out []ToolPin
	err := s.tx(ctx, orgID, func(st *dbq.Queries, _ pgx.Tx) error {
		rows, err := st.ListToolPins(ctx, dbq.ListToolPinsParams{ResourceID: resourceID, OrgID: orgID})
		out = toolPins(rows)
		return err
	})
	return out, err
}

// errToolChanged refuses an approval of a version the admin did not see.
var errToolChanged = fmt.Errorf("%w: tool changed since it was shown", apperr.ErrFailedPrecondition)

// approvable refuses the decision status about the stored pin cur when it is an
// approval that DecideToolPin does not allow.
func approvable(cur dbq.McpToolPin, status string, hash []byte, frozen bool) error {
	if status == PinApproved && !bytes.Equal(cur.Hash, hash) {
		return errToolChanged
	}
	if status == PinApproved && frozen && !changedSinceApproval(cur) {
		return orgstate.ErrFrozen
	}
	return nil
}

// DecideToolPin sets a pin of the organization of p (owner or admin) to
// status, approved or blocked, as p's decision. An approval needs hash, the
// version the admin saw: another stored hash is errToolChanged. While the plan of
// the organization is frozen an approval only gives back a tool that changed
// (changedSinceApproval), any other is orgstate.ErrFrozen.
func (s *Service) DecideToolPin(ctx context.Context, p principal.Principal, resourceID uuid.UUID, tool, status string, hash []byte, frozen bool) (ToolPin, error) {
	if !p.Manager() {
		return ToolPin{}, fmt.Errorf("%w: owner or admin only", apperr.ErrPermissionDenied)
	}
	if status != PinApproved && status != PinBlocked {
		return ToolPin{}, invalid("unknown pin status %q", status)
	}
	var out ToolPin
	err := s.tx(ctx, p.OrgID, func(st *dbq.Queries, tx pgx.Tx) error {
		key := dbq.GetToolPinForUpdateParams{ResourceID: resourceID, OrgID: p.OrgID, Tool: tool}
		cur, err := st.GetToolPinForUpdate(ctx, key)
		if err != nil {
			return err
		}
		if err := approvable(cur, status, hash, frozen); err != nil {
			return err
		}
		row, err := st.DecideToolPin(ctx, dbq.DecideToolPinParams{ResourceID: resourceID, OrgID: p.OrgID, Tool: tool,
			Status: status, DecidedBy: &p.UserID})
		if err != nil {
			return err
		}
		out = toolPin(row)
		action := map[string]string{PinApproved: "mcp.tool.approve", PinBlocked: "mcp.tool.block"}[status]
		return audit(ctx, tx, p.OrgID, action, resourceID, map[string]any{"tool": tool, "hash": hex.EncodeToString(row.Hash)})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ToolPin{}, fmt.Errorf("tool pin not found: %w", apperr.ErrNotFound)
	}
	return out, err
}

// changedSinceApproval reports whether r is blocked only because the tool changed:
// the version before was approved, and no admin blocked the tool since.
func changedSinceApproval(r dbq.McpToolPin) bool {
	return r.Status == PinBlocked && r.DecidedAt == nil
}

// SnapshotToolPins returns resource, tool, hash and status of the pins of the
// resources pool gatewayID serves, by resource and tool.
func (s *Service) SnapshotToolPins(ctx context.Context, orgID, gatewayID uuid.UUID) ([]ToolPin, error) {
	var out []ToolPin
	err := s.tx(ctx, orgID, func(st *dbq.Queries, _ pgx.Tx) error {
		rows, err := st.PoolToolPins(ctx, dbq.PoolToolPinsParams{OrgID: orgID, GatewayID: &gatewayID})
		for _, r := range rows {
			out = append(out, ToolPin{ResourceID: r.ResourceID, Tool: r.Tool, Hash: r.Hash, Status: r.Status})
		}
		return err
	})
	return out, err
}

// ApprovedToolPins returns the approved pins of the organization by resource and tool.
func (s *Service) ApprovedToolPins(ctx context.Context, orgID uuid.UUID) ([]ToolPin, error) {
	var out []ToolPin
	err := s.tx(ctx, orgID, func(st *dbq.Queries, _ pgx.Tx) error {
		rows, err := st.ApprovedToolPins(ctx, orgID)
		out = toolPins(rows)
		return err
	})
	return out, err
}

func toolPins(rows []dbq.McpToolPin) []ToolPin {
	out := make([]ToolPin, len(rows))
	for i, r := range rows {
		out[i] = toolPin(r)
	}
	return out
}

// toolPin leaves out a decision about a version before the last change.
func toolPin(r dbq.McpToolPin) ToolPin {
	if r.ChangedAt != nil && r.DecidedAt != nil && r.DecidedAt.Before(*r.ChangedAt) {
		r.DecidedAt, r.DecidedBy = nil, nil
	}
	return ToolPin{ResourceID: r.ResourceID, Tool: r.Tool, Status: r.Status, Description: r.Description, Hash: r.Hash,
		InputSchema: r.InputSchema, ReadOnlyHint: r.ReadOnlyHint, FirstSeenAt: r.FirstSeenAt, ChangedAt: r.ChangedAt,
		DecidedAt: r.DecidedAt, DecidedBy: r.DecidedBy}
}
