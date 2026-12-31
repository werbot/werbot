package sdk

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// SessionInfo is a session of an organization. UserID is the session's user,
// the sponsor of the run for an agent session (AgentRunID set); a deleted
// user or resource reads as uuid.Nil and empty names. Classes are the
// command classes of an exec, ResourceLabels the labels of its resource.
// EventsComplete is false while query events of the session may still be
// ingested: its querylog recording is not finished or a querylog.ingest job
// of the session is pending; a session without a querylog is complete.
// EndUnknown is true when the last part of its recording and of its query events
// may be missing, because the gateway did not report the end of the session and does
// not run it any more, or could not keep the recording (EndReason gateway_lost or
// recording_unavailable); an end that arrives later decides anew.
type SessionInfo struct {
	ID, OrgID, ResourceID, UserID                        uuid.UUID
	AgentRunID                                           *uuid.UUID
	ResourceName, ResourceType, Kind, Command, EndReason string
	Classes                                              []string
	ResourceLabels                                       map[string]string
	StartedAt                                            time.Time
	EndedAt                                              *time.Time
	Queries                                              int64
	EventsComplete, EndUnknown                           bool
}

// SessionEvent is a structured event of a session, never terminal output:
// its command (Kind "command"), a query event of its querylog (Kind as
// recorded: query, command, tool_call, …) or an audit event that targets the
// session (Kind is the audit action; a refused command has Decision "deny").
type SessionEvent struct {
	At                          time.Time
	Kind, Text, Decision, Error string
	Classes, Tables             []string
	Rows                        int64
}

// Sessions reads the sessions of an organization.
type Sessions interface {
	// Get returns session sessionID of orgID; another organization's or an
	// unknown session is ErrNotFound.
	Get(ctx context.Context, orgID, sessionID uuid.UUID) (SessionInfo, error)
	// Events returns the events of the session by time and their total.
	// With more than limit (1-5000) events it returns the first ⌈limit/2⌉
	// and the last ⌊limit/2⌋.
	Events(ctx context.Context, orgID, sessionID uuid.UUID, limit int) (events []SessionEvent, total int, err error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}

// SessionHook is told about every session the core closes, once per close,
// while the module's Feature is enforced. A session closed because its gateway
// was silent is open again when the gateway comes back and still runs it, and
// is closed again later. OnEnd runs in a savepoint of the
// closing transaction: its writes commit with the close; an error or a panic
// rolls back only its own writes and never keeps the session open. OnEnd has
// no time limit of its own: a slow hook delays the close, so it should only
// write (enqueue a job) and do its work later. The transaction runs in the
// organization s.OrgID; still filter every query by it.
type SessionHook interface {
	Feature() Feature
	OnEnd(ctx context.Context, tx pgx.Tx, s SessionInfo) error
}
