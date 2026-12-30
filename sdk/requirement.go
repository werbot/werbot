package sdk

import (
	"context"

	"github.com/google/uuid"
)

// SessionRequirement tells the core which sessions of a resource need its
// module: they open only on a gateway instance that runs the module, and the
// module may get the resource's admin credential there. Modules implement
// SessionRequirement: its method set is frozen in v1.
type SessionRequirement interface {
	// Feature gates the requirement: the core asks it only while Feature is
	// enforced.
	Feature() Feature
	// Require answers for q; an error refuses the session (fail closed). It
	// reads the database only: the starts of others wait for it.
	Require(ctx context.Context, q RequirementQuery) (Requirement, error)
}

// RequirementQuery is a session of a resource, or a credential read of the
// module outside a session (UserID nil).
type RequirementQuery struct {
	OrgID, ResourceID uuid.UUID
	UserID            *uuid.UUID // nil: no session (GatewayHost.Credential)
	Agent             bool       // the session is an agent's
}

// Requirement is the answer of a SessionRequirement.
type Requirement struct {
	Required bool // the session opens only on an instance that runs the module
	Admin    bool // the module gets the admin credential of the resource there
}
