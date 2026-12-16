package session_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
)

// checkCall is one call of a fake ModerationCheck.
type checkCall struct{ org, session, user uuid.UUID }

// moderateClient serves SessionService with check as the moderation check,
// replica as the replica id and the principal named by the X-User header.
func moderateClient(t *testing.T, e ticketEnv, check session.ModerationCheck, replica uuid.UUID,
	users map[string]principal.Principal) werbotv1connect.SessionServiceClient {
	t.Helper()
	h := session.NewSessionHandler(e.svc, nil)
	h.Moderation, h.ReplicaID = check, func() uuid.UUID { return replica }
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewSessionServiceHandler(h, connect.WithInterceptors(validate.NewInterceptor())))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := users[r.Header.Get("X-User")]; ok {
			r = r.WithContext(principal.With(r.Context(), p))
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return werbotv1connect.NewSessionServiceClient(srv.Client(), srv.URL)
}

// ModerateSession asks the moderation check with the caller's organization,
// the session and the caller, and issues a moderate ticket to this replica
// only for a moderated session the caller may moderate: not moderated (or no
// check) is FailedPrecondition, not allowed PermissionDenied, a failed check
// Unavailable, the caller's own session NotFound; an agent principal is
// refused before the check. Only the allowed call stores a ticket.
func TestModerateSessionRPC(t *testing.T) {
	e := newTicketEnv(t)
	replica := uuid.New()
	bob := e.a.Principal(e.a.OtherMemberID)
	agent := bob
	run := uuid.New()
	agent.AgentID, agent.RunID = &run, &run
	var (
		calls             []checkCall
		moderated, allows bool
		checkErr          error
	)
	check := func(_ context.Context, org, sessionID, user uuid.UUID) (bool, bool, error) {
		calls = append(calls, checkCall{org, sessionID, user})
		return moderated, allows, checkErr
	}
	users := map[string]principal.Principal{"bob": bob, "alice": e.a.Principal(e.a.MemberID), "agent": agent}
	c := moderateClient(t, e, check, replica, users)
	call := func(user string, id uuid.UUID) (*connect.Response[werbotv1.ModerateSessionResponse], error) {
		return c.ModerateSession(t.Context(), as(user, &werbotv1.ModerateSessionRequest{Id: id.String()}))
	}

	moderated, allows = true, true
	res, err := call("bob", e.mine)
	require.NoError(t, err)
	assert.Equal(t, []checkCall{{e.a.OrgID, e.mine, e.a.OtherMemberID}}, calls)
	var mode string
	var user, target uuid.UUID
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT mode, user_id, target_server_id FROM stream_ticket WHERE id = $1",
		res.Msg.GetTicketId()).Scan(&mode, &user, &target))
	assert.Equal(t, "moderate", mode)
	assert.Equal(t, []uuid.UUID{e.a.OtherMemberID, replica}, []uuid.UUID{user, target})

	_, err = call("alice", e.mine)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "own session")

	moderated, allows = true, false
	_, err = call("bob", e.mine)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.ErrorContains(t, err, "you cannot moderate this session")

	moderated, allows = false, false
	_, err = call("bob", e.mine)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.ErrorContains(t, err, "session is not moderated")

	moderated, allows, checkErr = true, true, fmt.Errorf("check: %w", apperr.ErrUnavailable)
	_, err = call("bob", e.mine)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a failed check refuses")

	n := len(calls)
	checkErr = nil
	_, err = call("agent", e.mine)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "an agent principal")
	assert.Len(t, calls, n, "the check never runs for an agent")

	_, err = moderateClient(t, e, nil, replica, users).ModerateSession(t.Context(),
		as("bob", &werbotv1.ModerateSessionRequest{Id: e.mine.String()}))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "no check: not moderated")
	assert.ErrorContains(t, err, "session is not moderated")
	assert.Equal(t, 1, e.tickets(t), "only the allowed call stored a ticket")

	_, err = c.ModerateSession(t.Context(), connect.NewRequest(&werbotv1.ModerateSessionRequest{Id: e.mine.String()}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "no principal")
}
