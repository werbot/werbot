package relay

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// addModerate stores a moderate ticket of user for session, addressed to
// the replica target, like ModerateSession on that replica.
func (f *fakeTickets) addModerate(user, session, target uuid.UUID) uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := uuid.New()
	f.m[id] = Ticket{ID: id, OrgID: f.org, UserID: user, InstanceID: f.inst, TargetServerID: target, Mode: "moderate", SessionID: &session}
	return id
}

// ClaimModerate readdresses an unspent moderate ticket of p for sessionID,
// like session's ClaimModerateTicket.
func (f *fakeTickets) ClaimModerate(_ context.Context, p principal.Principal, sessionID, ticketID, target uuid.UUID) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.m[ticketID]
	if !ok || t.Mode != "moderate" || t.UserID != p.UserID || t.SessionID == nil || *t.SessionID != sessionID {
		return uuid.Nil, apperr.ErrNotFound
	}
	t.TargetServerID = target
	f.m[ticketID] = t
	return f.inst, nil
}

// target is the replica ticket id is addressed to.
func (f *fakeTickets) target(id uuid.UUID) uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m[id].TargetServerID
}

func (s *spyTickets) ClaimModerate(ctx context.Context, p principal.Principal, sessionID, ticketID, target uuid.UUID) (uuid.UUID, error) {
	s.record(fmt.Sprintf("moderate %s %s %s", sessionID, ticketID, target))
	return s.fakeTickets.ClaimModerate(ctx, p, sessionID, ticketID, target)
}

// moderatePath is the moderator WebSocket of session with ticket.
func moderatePath(session uuid.UUID, ticket string) string {
	return "/api/sessions/" + session.String() + "/moderate?ticket=" + ticket
}
