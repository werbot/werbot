package session

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk"
)

// maxEvents is the largest limit of Events.
const maxEvents = 5000

// Events returns the structured events of session id of orgID by time and
// their total (sdk.Sessions.Events): its command, its query events and the
// audit events that target it. With more than limit (1-5000) events it keeps
// the first ⌈limit/2⌉ and the last ⌊limit/2⌋. Another organization's or an
// unknown session is apperr.ErrNotFound.
func (s *Service) Events(ctx context.Context, orgID, id uuid.UUID, limit int) (events []sdk.SessionEvent, total int, err error) {
	if limit < 1 || limit > maxEvents {
		return nil, 0, fmt.Errorf("session events limit must be 1-%d: %w", maxEvents, apperr.ErrInvalidArgument)
	}
	head, tail := (limit+1)/2, limit/2
	err = dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		events, total, err = readEvents(ctx, dbq.New(tx), orgID, id, int64(head), int64(tail))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, fmt.Errorf("session not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return nil, 0, err
	}
	if len(events) > limit {
		events = slices.Concat(events[:head], events[len(events)-tail:])
	}
	return events, total, nil
}

// readEvents reads the first head and the last tail events of each source
// and merges them by time: among them are the first head and the last tail
// of all, and with at most head + tail events in all, every one.
func readEvents(ctx context.Context, q *dbq.Queries, orgID, id uuid.UUID, head, tail int64) ([]sdk.SessionEvent, int, error) {
	src, err := q.SessionEventSources(ctx, dbq.SessionEventSourcesParams{ID: id, OrgID: orgID})
	if err != nil {
		return nil, 0, err
	}
	var events []sdk.SessionEvent
	total := int(src.QueryEvents + src.AuditEvents)
	if src.Command != "" {
		events = append(events, sdk.SessionEvent{At: src.StartedAt, Kind: "command", Text: src.Command, Classes: src.Classes})
		total++
	}
	queries, err := q.SessionQueryEvents(ctx, dbq.SessionQueryEventsParams{OrgID: orgID, SessionID: id, StartedAt: src.StartedAt, Head: head, Tail: tail})
	if err != nil {
		return nil, 0, err
	}
	for _, r := range queries {
		events = append(events, sdk.SessionEvent{At: r.T, Kind: r.Kind, Text: r.Text, Decision: r.Decision, Error: r.Error,
			Classes: r.Classes, Tables: r.Tables, Rows: r.Rows})
	}
	audits, err := q.SessionAuditEvents(ctx, dbq.SessionAuditEventsParams{OrgID: orgID, SessionID: id.String(), StartedAt: src.StartedAt, Head: head, Tail: tail})
	if err != nil {
		return nil, 0, err
	}
	for _, r := range audits {
		events = append(events, sdk.SessionEvent{At: r.CreatedAt, Kind: r.Action, Text: r.Text, Decision: r.Decision, Classes: r.Classes})
	}
	slices.SortStableFunc(events, func(a, b sdk.SessionEvent) int { return a.At.Compare(b.At) })
	return events, total, nil
}
