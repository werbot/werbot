// Package session records SSH sessions, each owned by one gateway instance.
package session

import (
	"context"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Session lifetime timings.
const (
	EndLostInterval     = 30 * time.Second // how often the end_lost job runs
	EndLostAfter        = 2 * time.Minute  // an instance silent this long lost its sessions
	EndLostStartupGrace = 2 * time.Minute  // after a restart, instances need time to heartbeat again
)

// The end reasons after which a part of the recording may be missing (endUnknown).
const (
	reasonGatewayLost          = "gateway_lost"
	reasonRecordingUnavailable = "recording_unavailable"
)

// Start describes a session that has just begun.
type Start struct {
	OrgID, UserID, ResourceID, GatewayID, InstanceID uuid.UUID
	ClientIP                                         netip.Addr
	Kind, Target                                     string     // Kind "" is "terminal"
	Front                                            string     // "ssh" | "web" | "https"; "" is "ssh"
	Transport                                        string     // "tcp" | "ws" | "internal" | "relay"; "" is "tcp"
	Command                                          string     // exec only; "" is NULL
	Classes                                          []string   // exec only; nil is NULL
	Paths                                            []string   // nil is NULL
	AgentRunID                                       *uuid.UUID // an agent's session
	ToolCallID                                       *uuid.UUID // stored only when it is a tool call of AgentRunID
	AppSessionID                                     *uuid.UUID // an https session's live app session of the same user, resource, pool and run
	ParentID                                         *uuid.UUID // a child's open parent session, whose front, transport, client address and run it takes
	DBName                                           string     // the database a client asked for; "" adds no audit key
	// AuthAt is when the server authenticated the session's user for the
	// connection that asks for it (zero: unknown, an older gateway); a session
	// authenticated at or before the member's last sessions revoke is refused.
	AuthAt time.Time
	// Guard runs in the start transaction before the insert; its error refuses the start.
	Guard func(ctx context.Context, tx pgx.Tx) error
	// AccessLeft, when set, receives what is left of the support access of the user
	// by the database clock, more than zero; it is not touched for a regular member.
	AccessLeft *time.Duration
	// Support decides a session of support access before it is recorded; its error
	// refuses the start. It is not called for a regular member. nil allows.
	Support func(ctx context.Context) error
}

// Result is what a session ran: for a console, the last checked command, its
// classes and the paths it touched; for an exec, its exit code and the SHA-256
// of its recorded output; for a querylog session, its query count.
type Result struct {
	Command        string
	Classes, Paths []string
	ExitCode       *int32        // nil is NULL
	OutputSHA256   []byte        // 32 bytes; nil is NULL
	Queries        int64         // never lowers the stored count
	SecretFetches  []SecretFetch // audited as secret.fetch, in the first close only
}

// SecretFetch is one credential reference a session resolved; Error is ""
// for a fetched value, else the refusal text. Mount and Version are those of
// a vault reference, VersionID the version of another kind; Refetch marks a
// value read again after the target refused the first. It never holds the
// value. Like
// tunnel.SecretFetch it aliases an unnamed struct, so a tunnel.SessionResult
// converts to a Result.
type SecretFetch = struct {
	Store, Mount, Path string
	Version            int32
	Error              string
	VersionID          string
	Refetch            bool
}

// Counters are a session's traffic totals since it began.
type Counters struct {
	SessionID                                      uuid.UUID
	BytesUp, BytesDown, DatagramsUp, DatagramsDown int64
}

// Denial is one refused connection attempt reported by a gateway.
type Denial struct {
	UserID                                         *uuid.UUID
	KeyFingerprint, Resource, Kind, Target, Reason string
	ClientIP                                       netip.Addr
	At                                             time.Time
	SessionID                                      *uuid.UUID // set for a command denied inside a session
	Classes, Paths, Reasons                        []string
	AgentRunID                                     *uuid.UUID // the agent run of the attempt
}
