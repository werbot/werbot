// Package audit serves the read-only event journal of an organization and of
// the installation.
package audit

import (
	"net/netip"
	"time"

	"github.com/google/uuid"
)

// Event is one audit record. ActorUserID is nil for gateway and system events
// and once the user is deleted; ActorLogin is then empty, and for support access the
// name of the request, also without the account. IP is the zero value when unknown.
type Event struct {
	ID                            uuid.UUID
	ActorUserID                   *uuid.UUID
	ActorLogin, ActorKind, Action string
	TargetType, TargetID          string
	IP                            netip.Addr
	Data                          map[string]any
	CreatedAt                     time.Time
}

// Filter narrows ListEvents and ListInstanceEvents.
type Filter struct {
	Action               string // "session" → session.*; "session.start" → exact match
	ActorUserID          *uuid.UUID
	Actor                string // a member of the organization by login (any case) or email; no member matches nothing; any user in ListInstanceEvents
	TargetType, TargetID string
	From, To             *time.Time // [From, To) by created_at
	Page, PageSize       int        // Page 0 is 1; PageSize 0 is 50, above 200 is 200
}
