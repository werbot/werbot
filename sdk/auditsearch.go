package sdk

import (
	"time"

	"github.com/google/uuid"
)

// AuditFilter narrows an audit search of the caller's organization. Action
// is an action ("session.start") or a prefix of actions ("session" matches
// session.*); Actor is a member of the organization by login (any case) or
// email, and no member matches nothing; From and To bound created_at as
// [From, To), a zero time leaves that side open; Limit is 1–50.
type AuditFilter struct {
	Action, Actor, TargetType, TargetID string
	From, To                            time.Time
	Limit                               int
}

// AuditRecord is one audit event without its data. ActorUserID is nil for
// gateway and system events and once the user is deleted; ActorLogin is
// then empty.
type AuditRecord struct {
	ID                                                  uuid.UUID
	ActorUserID                                         *uuid.UUID
	Action, ActorKind, ActorLogin, TargetType, TargetID string
	CreatedAt                                           time.Time
}
