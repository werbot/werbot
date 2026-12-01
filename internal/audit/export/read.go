package export

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/audit/dbq"
)

// Read returns up to limit events of orgID in stream s after from, in (xid,
// id) order, only from transactions that ended before the oldest running one:
// an event committed later with an earlier xid is never skipped. It runs in
// the caller's transaction, which moves the cursor, and assigns it no xid.
func Read(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, s Stream, from Cursor, limit int) (Batch, error) {
	var (
		ns   []Native
		last Cursor
		err  error
	)
	switch s {
	case StreamAudit:
		ns, last, err = readAudit(ctx, dbq.New(tx), orgID, from, limit)
	case StreamQueries:
		ns, last, err = readQueries(ctx, dbq.New(tx), orgID, from, limit)
	default:
		return Batch{}, fmt.Errorf("export: unknown stream %q", s)
	}
	if err != nil {
		return Batch{}, fmt.Errorf("export: read %s: %w", s, err)
	}
	b := Batch{Events: make([]Event, len(ns)), NextXID: last.XID, NextID: last.ID}
	for i, n := range ns {
		if b.Events[i], err = eventOf(n); err != nil {
			return Batch{}, err
		}
	}
	return b, nil
}

// lim is limit as the int4 of LIMIT.
func lim(limit int) int32 { return int32(min(limit, math.MaxInt32)) } //nolint:gosec // capped above

// eventOf encodes n as the Event that carries it.
func eventOf(n Native) (Event, error) {
	raw, err := json.Marshal(n)
	if err != nil {
		return Event{}, fmt.Errorf("export: encode event %s: %w", n.ID, err)
	}
	return Event{ID: n.ID, OrgID: n.OrgID, XID: n.XID, Category: n.Category, Action: n.Action, TargetID: n.Target.ID, Time: n.Time, Raw: raw}, nil
}

// readQueries reads query events; their session, user, resource and agent
// come from joins of the same statement.
func readQueries(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, from Cursor, limit int) ([]Native, Cursor, error) {
	rows, err := q.ReadQueryEvents(ctx, dbq.ReadQueryEventsParams{
		OrgID: orgID, CursorXid: from.XID, CursorID: from.ID, Lim: lim(limit),
	})
	if err != nil || len(rows) == 0 {
		return nil, from, err
	}
	ns := make([]Native, len(rows))
	for i, r := range rows {
		ns[i] = queryNative(orgID, r)
	}
	r := rows[len(rows)-1]
	return ns, Cursor{XID: r.Xid, ID: r.ID}, nil
}

// queryNative is the Native of one query event; its actor is the session's
// user, or the gateway that wrote the querylog when the session is unknown.
func queryNative(orgID uuid.UUID, r dbq.ReadQueryEventsRow) Native {
	n := Native{
		ID: r.ID, OrgID: orgID, XID: r.Xid, Category: CategoryOf(StreamQueries, r.Kind), Action: "query." + r.Kind, Time: r.CreatedAt.UTC(),
		Actor:     NativeActor{Kind: "gateway"},
		Target:    NativeTarget{Type: "resource", Name: r.ResourceName, ResourceType: r.ResourceType},
		SessionID: &r.SessionID, SessionKind: r.SessionKind,
		Query: &NativeQuery{T: r.T.UTC(), Kind: r.Kind, Text: r.Text, Classes: r.Classes, Tables: r.Tables, Decision: r.Decision,
			Rows: r.Rows, DurationUS: r.DurationUs, Error: r.Error, DBName: cmp.Or(r.Db, r.ResourceName)},
	}
	if r.UserID != nil {
		n.Actor = NativeActor{Kind: "user", UserID: r.UserID, Login: r.UserLogin, Email: r.UserEmail, AgentRunID: r.AgentRunID, Agent: r.AgentName}
	}
	if r.ResourceID != nil {
		n.Target.ID = r.ResourceID.String()
	}
	if r.ClientIp != nil {
		n.IP = r.ClientIp.String()
	}
	return n
}
