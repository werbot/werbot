//go:build unix

package app

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// ends asks api to end every session of p and expects the outcome want.
func (s *lostStand) ends(t *testing.T, api werbotv1connect.SessionServiceClient, p *lostPerson, want werbotv1.TerminateOutcome) {
	t.Helper()
	for _, id := range p.ids {
		res, err := api.TerminateSession(t.Context(), connect.NewRequest(&werbotv1.TerminateSessionRequest{Id: id.String(), Reason: "why"}))
		require.NoError(t, err)
		assert.Equal(t, want, res.Msg.GetOutcome())
	}
}

// signOut ends the sessions of p as a sign-out by the identity provider does, away of
// them on a gateway that is away.
func (s *lostStand) signOut(t *testing.T, p *lostPerson, away int) {
	t.Helper()
	require.NoError(t, dbx.InOrg(t.Context(), s.pool, s.orgID(t), uuid.Nil, func(tx pgx.Tx) error {
		return s.services(t).Identity.RevokeSessions(t.Context(), tx, s.orgID(t), p.user, identity.ReasonIdP)
	}))
	var data map[string]any
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT data FROM audit_event WHERE action = 'member.sessions.revoke' AND target_id = $1", p.user.String()).Scan(&data))
	assert.Equal(t, map[string]any{"reason": "idp", "sessions": 3.0, "gateway_away": float64(away)}, data)
}

// active is how many sessions the list of the active ones has, and how many of them are
// on a gateway that is away.
func (s *lostStand) active(t *testing.T) (total, away int32) {
	t.Helper()
	page, err := s.sessionsAPI(t).ListSessions(t.Context(), connect.NewRequest(&werbotv1.ListSessionsRequest{Status: werbotv1.SessionStatus_SESSION_STATUS_ACTIVE, PageSize: 1}))
	require.NoError(t, err)
	return page.Msg.GetTotal(), page.Msg.GetGatewayAway()
}

// TestE2ELostSessions: a gateway loses its link, the server ends its sessions, and they go
// on. Whoever asks to end one, a person or a sign-out, before the server ended it,
// after that at a server that stops, or once the gateway is back, at another server: it
// ends. The answer says whether it has. The other sessions are open again and go on, those
// of another organization are not touched, and one request is one event.
func TestE2ELostSessions(t *testing.T) {
	s := newLostStand(t)
	const ended, pending = werbotv1.TerminateOutcome_TERMINATE_OUTCOME_ENDED, werbotv1.TerminateOutcome_TERMINATE_OUTCOME_PENDING
	_, tunnelB := s.replicaWith(t)
	c, _ := s.replicaWith(t)
	people := make([]*lostPerson, 7)
	for i := range people {
		people[i] = s.person(t)
	}
	openEnds, openSignOut, lostEnds, lostSignOut, backEnds, backSignOut, nobody := people[0], people[1], people[2], people[3], people[4], people[5], people[6]
	api := s.sessionsAPI(t)
	orgB := dbtest.Org(t, s.sys)
	inB := dbtest.Instance(t, s.sys, orgB, dbtest.Gateway(t, s.sys, orgB, "gw"))
	s.write(t, "INSERT INTO session (org_id, user_id, client_ip, gateway_instance_id) SELECT $1, $2, '10.0.0.1', $3 FROM generate_series(1, 3)",
		orgB, dbtest.User(t, s.sys, orgB, "member"), inB)
	s.write(t, "UPDATE gateway_instance SET last_seen_at = now() - interval '3 minutes' WHERE id = $1", inB)
	ofB := func() (digest string) {
		require.NoError(t, s.sys.QueryRow(t.Context(), `SELECT (SELECT string_agg(s::text, ';' ORDER BY id) FROM session s WHERE org_id = $1)
			|| (SELECT count(*) FROM audit_event WHERE org_id = $1)`, orgB).Scan(&digest))
		return digest
	}

	s.link.silent.Store(true)
	s.silentFor(t, time.Minute)
	s.ends(t, api, openEnds, pending)
	s.signOut(t, openSignOut, 3)
	s.lose(t)
	before := ofB()
	total, away := s.active(t)
	assert.Equal(t, [2]int32{21, 21}, [2]int32{total, away}, "all of them may still run")
	s.ends(t, werbotv1connect.NewSessionServiceClient(s.aliceHTTP(t), c.api), lostEnds, pending)
	c.stop()
	s.signOut(t, lostSignOut, 3)
	s.goOn(t, "without the link", people...)

	s.link.back(tunnelB)
	s.over(t, "asked while the link was away", openEnds, openSignOut, lostEnds, lostSignOut)
	s.goOn(t, "after the link is back", backEnds, backSignOut, nobody)
	total, away = s.active(t)
	assert.Equal(t, [2]int32{9, 0}, [2]int32{total, away})
	s.ends(t, api, backEnds, ended)
	s.signOut(t, backSignOut, 0)
	s.over(t, "asked after the link was back", backEnds, backSignOut)
	s.goOn(t, "nobody asked", nobody)

	for i := range 3 {
		assert.Equal(t, []string{"session.start", "session.terminate", "session.end", "session.found", "session.end"}, s.actions(t, openEnds.ids[i]))
		assert.Equal(t, []string{"session.start", "session.end", "session.terminate", "session.found", "session.end"}, s.actions(t, lostEnds.ids[i]))
		assert.Equal(t, []string{"session.start", "session.end", "session.found", "session.terminate", "session.end"}, s.actions(t, backEnds.ids[i]))
		assert.Equal(t, []string{"session.start", "session.end", "session.found"}, s.actions(t, nobody.ids[i]))
	}
	assert.Equal(t, before, ofB())
}

// TestE2EShortLoss: a request to end a session gets no answer of a gateway that has just
// lost its link and reaches it once the link is back, before the server gives it up. A
// web terminal ends with the link, and nobody takes it for a session that may still run.
func TestE2EShortLoss(t *testing.T) {
	s := newLostStand(t)
	p, other := s.person(t), s.person(t)
	web := s.webTerminal(t)
	s.link.silent.Store(true)
	s.ends(t, s.sessionsAPI(t), &lostPerson{ids: p.ids[:1]}, werbotv1.TerminateOutcome_TERMINATE_OUTCOME_PENDING)
	s.goOn(t, "without the link", p, other)
	s.link.back(s.link.to)
	s.over(t, "after the link is back", &lostPerson{ids: p.ids[:1], uses: p.uses[:1]})
	s.goOn(t, "after the link is back", &lostPerson{uses: p.uses[1:]}, other)
	assert.Equal(t, []string{"session.start", "session.terminate", "session.end"}, s.actions(t, p.ids[0]))
	require.Eventually(t, func() bool {
		return s.count(t, "SELECT count(*) FROM session WHERE id = $1 AND ended_at IS NOT NULL AND lost_at IS NULL", web) == 1
	}, 90*time.Second, 100*time.Millisecond)
}

// webTerminal opens a web terminal of alice through the gateway behind the link; the server
// takes any gateway of the pool.
func (s *lostStand) webTerminal(t *testing.T) (id uuid.UUID) {
	t.Helper()
	for range 40 {
		w := dialWSAs(t, s.url, s.aliceHTTP(t), "/api/terminal?resource=box&cols=100&rows=30")
		w.send("echo hi\r")
		w.expect("echo hi")
		id = s.liveSession(t, "web", s.box)
		if s.count(t, "SELECT count(*) FROM session WHERE id = $1 AND gateway_instance_id = $2", id, s.instance) == 1 {
			return id
		}
		require.NoError(t, w.conn.CloseNow())
		require.Eventually(t, func() bool {
			return s.count(t, "SELECT count(*) FROM session WHERE id = $1 AND ended_at IS NOT NULL", id) == 1
		}, settle, 50*time.Millisecond)
	}
	require.FailNow(t, "every web terminal went to the other gateway")
	return id
}
