package session

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/dbq"
)

const (
	defaultPageSize = 50
	maxPageSize     = 200
	maxPage         = 10_000_000 // as the proto rule; (maxPage-1)*maxPageSize fits int32
)

// ListFilter narrows ListSessions. A member sees only their own sessions.
type ListFilter struct {
	UserID, ResourceID *uuid.UUID
	ParentID           *uuid.UUID // the children of this session
	From, To           *time.Time // [From, To) by started_at
	Status             string     // "" | "active" (also Summary.GatewayAway) | "ended"
	Page, PageSize     int        // Page 0 is 1; PageSize 0 is 50, above 200 is 200
}

// Summary is a session with its user, resource and recording state.
// The ids are nil once the user, resource or gateway is deleted. SupportRequestID
// is the request of a person of support, whose UserLogin is the name in it; nil
// for anybody else. Live is an
// open terminal session with a gateway instance: it can be watched or terminated.
type Summary struct {
	ID                                 uuid.UUID
	UserID, ResourceID, GatewayID      *uuid.UUID
	SupportRequestID                   *uuid.UUID
	ParentID                           *uuid.UUID // the session a child runs in; nil for any other
	UserLogin, ResourceName, EndReason string
	ClientIP                           netip.Addr
	StartedAt                          time.Time
	EndedAt                            *time.Time
	Chunks                             int
	Bytes                              int64
	Finished                           bool
	Incomplete                         bool // some of its chunks were deleted before it had to stay
	EndUnknown                         bool // the last part of its recording may be missing (endUnknown)
	Kind, Target, Command, Front       string
	Live                               bool
	Classes                            []string
	Paths                              []string
	BytesUp, BytesDown                 int64
	DatagramsUp, DatagramsDown         int64
	Queries                            int64  // querylog lines
	RecordFormat                       string // "asciicast" | "querylog"; "" without a recording
	store                              string // recording.store; "" without a recording
	// GatewayAway: the server ended the session because its gateway was silent
	// (EndLost), and the gateway, which may still run it, is not back.
	GatewayAway bool
	// EndRequested: somebody asked to end the session, and it may still run.
	EndRequested bool
}

// Page is one page of sessions. Next is the next page number, 0 after the last. Total
// counts the sessions that match the filter and GatewayAway those of them whose gateway
// is away; both are 0 on a page past the last.
type Page struct {
	Sessions                 []Summary
	Next, Total, GatewayAway int
}

// ListSessions returns one page of the organization's sessions, newest first,
// and the next page number (0 after the last).
func (s *Service) ListSessions(ctx context.Context, p principal.Principal, f ListFilter) ([]Summary, int, error) {
	page, err := s.ListSessionsPage(ctx, p, f)
	return page.Sessions, page.Next, err
}

// ListSessionsPage is ListSessions with the numbers of Page.
func (s *Service) ListSessionsPage(ctx context.Context, p principal.Principal, f ListFilter) (Page, error) {
	if f.Page < 0 || f.Page > maxPage || f.PageSize < 0 || (f.Status != "" && f.Status != "active" && f.Status != "ended") ||
		(f.From != nil && f.To != nil && !f.To.After(*f.From)) {
		return Page{}, fmt.Errorf("invalid session filter: %w", apperr.ErrInvalidArgument)
	}
	if !seesAll(p) {
		if f.UserID != nil && *f.UserID != p.UserID {
			return Page{}, fmt.Errorf("members see only their own sessions: %w", apperr.ErrPermissionDenied)
		}
		f.UserID = &p.UserID
	}
	page, size := max(f.Page, 1), min(f.PageSize, maxPageSize)
	if size == 0 {
		size = defaultPageSize
	}
	rows, err := s.list(ctx, p, dbq.ListSessionsParams{
		OrgID: p.OrgID, UserID: f.UserID, ResourceID: f.ResourceID, ParentID: f.ParentID, FromTs: f.From, ToTs: f.To, Status: f.Status,
		RowOffset: int32((page - 1) * size), RowLimit: int32(size + 1), //nolint:gosec // page <= maxPage, size <= maxPageSize
	})
	if err != nil {
		return Page{}, fmt.Errorf("session: list: %w", err)
	}
	var out Page
	if len(rows) > 0 {
		out.Total, out.GatewayAway = int(rows[0].Total), int(rows[0].GatewayAwayTotal)
	}
	if len(rows) > size { // the extra row proves a next page
		rows, out.Next = rows[:size], page+1
	}
	out.Sessions = make([]Summary, len(rows))
	for i, r := range rows {
		out.Sessions[i] = summary(r)
	}
	return out, nil
}

// seesAll is true for the roles that see every session of the organization; any other role sees its own.
func seesAll(p principal.Principal) bool {
	return p.Role == principal.RoleOwner || p.Role == principal.RoleAdmin
}

// GetSession returns one session; one the principal may not see is apperr.ErrNotFound.
func (s *Service) GetSession(ctx context.Context, p principal.Principal, id uuid.UUID) (Summary, error) {
	arg := dbq.ListSessionsParams{OrgID: p.OrgID, ID: &id, RowLimit: 1}
	if !seesAll(p) {
		arg.UserID = &p.UserID
	}
	rows, err := s.list(ctx, p, arg)
	if err != nil {
		return Summary{}, fmt.Errorf("session: get: %w", err)
	}
	if len(rows) == 0 {
		return Summary{}, fmt.Errorf("session not found: %w", apperr.ErrNotFound)
	}
	return summary(rows[0]), nil
}

func (s *Service) list(ctx context.Context, p principal.Principal, arg dbq.ListSessionsParams) (rows []dbq.ListSessionsRow, err error) {
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		rows, err = newStore(tx).ListSessions(ctx, arg)
		return err
	})
	return rows, err
}

func summary(r dbq.ListSessionsRow) Summary {
	return Summary{ID: r.ID, UserID: r.UserID, ResourceID: r.ResourceID, GatewayID: r.GatewayID, SupportRequestID: r.SupportRequestID, ParentID: r.ParentID,
		UserLogin: r.UserLogin, ResourceName: r.ResourceName, EndReason: r.EndReason,
		ClientIP: r.ClientIp, StartedAt: r.StartedAt, EndedAt: r.EndedAt,
		Chunks: int(r.Chunks), Bytes: r.Bytes, Finished: r.Finished, Incomplete: r.Incomplete, EndUnknown: endUnknown(r.EndReason, r.GatewayAway, r.RecordFormat != "", r.ParentID != nil, r.ResourceType, r.Kind),
		Kind: r.Kind, Target: r.Target, Command: r.Command, Front: r.Front, Live: r.Live, Classes: r.Classes, Paths: r.Paths, BytesUp: r.BytesUp, BytesDown: r.BytesDown,
		DatagramsUp: r.DatagramsUp, DatagramsDown: r.DatagramsDown, Queries: r.Queries, RecordFormat: r.RecordFormat, store: r.RecordStore, GatewayAway: r.GatewayAway, EndRequested: r.EndRequested}
}
