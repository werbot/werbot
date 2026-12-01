package export

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Event is one audit or query event as Read returns it; Raw is its Native
// JSON, XID the xid of its transaction.
type Event struct {
	ID, OrgID        uuid.UUID
	XID              uint64
	Category, Action string
	TargetID         string
	Time             time.Time
	Raw              json.RawMessage
}

// Native is the format-independent event: the native format delivers it as
// is, OCSF and CEF map it.
type Native struct {
	ID          uuid.UUID      `json:"id"`
	OrgID       uuid.UUID      `json:"org_id"`
	XID         uint64         `json:"-"` // the xid of its transaction, for the cursor
	Category    string         `json:"category"`
	Action      string         `json:"action"` // query events: "query.<kind>"
	Time        time.Time      `json:"time"`   // when the row was written
	Actor       NativeActor    `json:"actor"`
	Target      NativeTarget   `json:"target"`
	IP          string         `json:"ip,omitempty"`
	SessionID   *uuid.UUID     `json:"session_id,omitempty"`
	SessionKind string         `json:"session_kind,omitempty"`
	Data        map[string]any `json:"data,omitempty"`  // audit_event.data
	Query       *NativeQuery   `json:"query,omitempty"` // query events only
}

// NativeActor is who acted; for an agent run the user is its sponsor.
type NativeActor struct {
	Kind       string     `json:"kind"` // user, gateway or system
	UserID     *uuid.UUID `json:"user_id,omitempty"`
	Login      string     `json:"login,omitempty"`
	Email      string     `json:"email,omitempty"`
	AgentRunID *uuid.UUID `json:"agent_run_id,omitempty"`
	Agent      string     `json:"agent,omitempty"` // agent name
}

// NativeTarget is what the event acted on. Name and ResourceType are the
// resource's, for a resource target or the resource of a session target.
type NativeTarget struct {
	Type         string `json:"type,omitempty"`
	ID           string `json:"id,omitempty"`
	Name         string `json:"name,omitempty"`
	ResourceType string `json:"resource_type,omitempty"`
}

// NativeQuery is one querylog line (query_event).
type NativeQuery struct {
	T          time.Time `json:"t"` // when the operation ran
	Kind       string    `json:"kind"`
	Text       string    `json:"text,omitempty"`
	Classes    []string  `json:"classes,omitempty"`
	Tables     []string  `json:"tables,omitempty"`
	Decision   string    `json:"decision,omitempty"`
	Rows       int64     `json:"rows,omitempty"`
	DurationUS int64     `json:"duration_us,omitempty"`
	Error      string    `json:"error,omitempty"`
	DBName     string    `json:"db_name,omitempty"` // query_event.db, else the resource name (Ruling C16)
}

// Stream is one cursor of a sink: audit_event or query_event.
type Stream string

// Streams.
const (
	StreamAudit   Stream = "audit"
	StreamQueries Stream = "queries"
)

// Cursor is a position in a stream; the zero value is its start.
type Cursor struct {
	XID uint64
	ID  uuid.UUID
}

// Batch is one Read; NextXID and NextID are the position of its last event,
// or the cursor read from when it is empty.
type Batch struct {
	Events  []Event
	NextXID uint64
	NextID  uuid.UUID
}

// CategoryOf is the sink category of an event: name is the action of an
// audit event or the kind of a query event.
func CategoryOf(s Stream, name string) string {
	if s == StreamQueries {
		if name == "tool_call" {
			return "tool_calls"
		}
		return "queries"
	}
	if strings.HasPrefix(name, "session.") || strings.HasPrefix(name, "recording.") {
		return "sessions"
	}
	return "audit"
}
