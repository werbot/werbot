package tunnel

import (
	"context"

	"github.com/google/uuid"
)

// supportOf is the support access request of the session sessionID that caused a
// report of g about resourceID: nil for a regular member's and without a session (an
// older gateway). A session that is not one of the calling instance on that resource
// refuses the report.
func (h *Handler) supportOf(ctx context.Context, g Gateway, resourceID uuid.UUID, sessionID string) (*uuid.UUID, error) {
	id, err := optionalID(sessionID, "session_id")
	if err != nil || id == nil {
		return nil, err
	}
	support, err := h.d.Sessions.SessionSupport(ctx, g.OrgID, g.InstanceID, resourceID, *id)
	if err != nil {
		return nil, h.fail(ctx, "session of a report", err)
	}
	return support, nil
}
