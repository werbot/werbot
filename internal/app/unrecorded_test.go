package app

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/tunnel"
)

// goneIngest begins a recording after the gateway gave up its call.
type goneIngest struct {
	tunnel.RecordingIngest
	leave context.CancelFunc // ends the call of the gateway
}

func (g goneIngest) Begin(ctx context.Context, orgID, sessionID uuid.UUID) error {
	g.leave()
	<-ctx.Done()
	return g.RecordingIngest.Begin(ctx, orgID, sessionID)
}

// endOf is how a session ended and what its session.end events name.
type endOf struct {
	Open   bool
	Reason string
	Events []string // org, actor kind, actor, target, reason
}

func (s agentStage) endOf(t *testing.T, id uuid.UUID) (e endOf) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(context.Background(), `SELECT ended_at IS NULL, coalesce(end_reason, ''),
		ARRAY(SELECT concat_ws(' ', e.org_id, e.actor_kind, coalesce(e.actor_user_id::text, '-'), e.target_type, e.target_id, e.data->>'reason')
			FROM audit_event e WHERE e.action = 'session.end' AND e.data->>'session_id' = s.id::text)
		FROM session s WHERE s.id = $1`, id).Scan(&e.Open, &e.Reason, &e.Events))
	return e
}

// newest is the last session of organization org.
func (s agentStage) newest(t *testing.T, org uuid.UUID) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(context.Background(), "SELECT id FROM session WHERE org_id = $1 ORDER BY started_at DESC LIMIT 1", org).Scan(&id))
	return id
}

// A gateway that gives up its start before the recording begins never learns of
// the session: the server ends it at once, once, in its organization only.
func TestStartGivenUpEndsSession(t *testing.T) {
	s := newAgentStage(t)
	b := dbtest.Seed(t, s.pool)
	ofB := b.StartSession(t, s.pool, b.MemberID)
	ctx, leave := context.WithCancel(t.Context())
	s.d.Recordings = goneIngest{s.d.Recordings, leave}
	_, err := s.client(t, s.f).StartSession(ctx, execOf(s.f, s.f.MemberID, ""))
	require.Equal(t, connect.CodeCanceled, connect.CodeOf(err), "%v", err)

	want := endOf{Reason: "error", Events: []string{s.f.OrgID.String() + " gateway - resource " + s.f.ResourceID.String() + " error"}}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, want, s.endOf(t, s.newest(t, s.f.OrgID)))
	}, 5*time.Second, 50*time.Millisecond, "the session ends without a heartbeat")
	assert.Equal(t, endOf{Open: true, Events: []string{}}, s.endOf(t, ofB), "the other organization")
}

// A session whose number the gateway has stays open when the call of its start is
// cancelled a moment later; only its own end closes it.
func TestStartAnsweredStaysOpen(t *testing.T) {
	s := newAgentStage(t)
	c := s.client(t, s.f)
	ctx, leave := context.WithCancel(t.Context())
	res, err := c.StartSession(ctx, execOf(s.f, s.f.MemberID, ""))
	require.NoError(t, err)
	leave()
	id := uuid.MustParse(res.Msg.GetSessionId())
	require.Never(t, func() bool { return !s.endOf(t, id).Open }, 500*time.Millisecond, 50*time.Millisecond, "the session lives")

	_, err = c.EndSession(t.Context(), connect.NewRequest(&gatewayv1.EndSessionRequest{SessionId: id.String(), Reason: "closed"}))
	require.NoError(t, err)
	assert.Equal(t, endOf{Reason: "closed", Events: []string{s.f.OrgID.String() + " gateway - resource " + s.f.ResourceID.String() + " closed"}}, s.endOf(t, id))
}
