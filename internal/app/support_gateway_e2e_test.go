//go:build unix

package app

import (
	"context"
	"crypto/sha256"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// supportPerson is a person of support in alice's organization.
type supportPerson struct {
	user, request uuid.UUID
	hc            *http.Client // their browser
}

// support lets a new person of support into alice's organization for an hour.
func (s *stack) support(t *testing.T) supportPerson {
	t.Helper()
	org := s.orgID(t)
	user, request := dbtest.NewSupport(t, s.pool, dbtest.Tenant{ID: org, Name: "Customer"})
	dbtest.GrantSupport(t, s.pool, request)
	return supportPerson{user, request, clientIn(t, s.sys, org, user)}
}

// endsIn moves the end of the access of p to d from now and returns it.
func (s *stack) endsIn(t *testing.T, p supportPerson, d time.Duration) (end time.Time) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), `UPDATE membership SET expires_at = clock_timestamp() + make_interval(secs => $2)
		WHERE user_id = $1 RETURNING expires_at`, p.user, d.Seconds()).Scan(&end))
	return end
}

// revoke ends the access of p at once.
func (s *stack) revoke(t *testing.T, p supportPerson) {
	t.Helper()
	org, svc := s.orgID(t), s.services(t)
	require.NoError(t, dbx.System(t.Context(), s.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
		return svc.Identity.RemoveSupportMember(t.Context(), tx, org, p.user, p.request)
	}))
}

// marked counts the events of action about target, and of them those with the mark of p.
func (s *stack) marked(t *testing.T, p supportPerson, action string, target uuid.UUID) (all, marked int) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE data->>'support_request_id' = $3)
		FROM audit_event WHERE action = $1 AND target_id = $2`, action, target.String(), p.request.String()).Scan(&all, &marked))
	return all, marked
}

// TestSupportLiveViewEnds: a running live view of support closes at the end of the
// access and within TerminateMax of a revoke; the session it shows and the live view of
// a member go on.
func TestSupportLiveViewEnds(t *testing.T) {
	s := startStack(t)
	box := s.sshReady(t, "box")
	c := s.console(t, s.gwSSH, "alice+box")
	c.send("echo ready")
	c.expect("echo ready\r\n")
	live := "/api/sessions/" + s.liveSession(t, "ssh", box).String() + "/live"
	ofMember := dialWS(t, s, live)
	timed, revoked := s.support(t), s.support(t)
	watch := func(p supportPerson) *wsConn {
		w := dialWSAs(t, s.url, p.hc, live)
		w.expectText(`{"type":"resize","cols":120,"rows":40}`)
		return w
	}
	inTime, atRevoke := watch(timed), watch(revoked)
	c.send("echo shown")
	inTime.expect("echo shown")
	atRevoke.expect("echo shown")
	ended := func(w *wsConn) {
		t.Helper()
		code, reason := w.closeStatus()
		assert.Equal(t, websocket.StatusCode(4003), code)
		assert.Equal(t, "support_access", reason)
	}

	left := 3 * time.Second
	set := time.Now()
	s.endsIn(t, timed, left)
	ended(inTime)
	assert.GreaterOrEqual(t, time.Since(set), left)
	assert.Less(t, time.Since(set), left+terminateWithin)

	select {
	case <-atRevoke.closed:
		t.Fatal("the end of one access closed the live view of another")
	default:
	}
	s.revoke(t, revoked)
	called := time.Now()
	ended(atRevoke)
	assert.Less(t, time.Since(called), terminateWithin)

	c.send("echo after")
	c.expect("echo after\r\n")
	ofMember.expect("echo after")
	assert.NotContains(t, inTime.out.String()+atRevoke.out.String(), "echo after")
}

// TestSupportSessionEndsInTime: the gateway ends the web terminal of support at the end
// of the access, which it knows since the start, says why and reports it. The host key
// that this session pinned first has the mark of the access.
func TestSupportSessionEndsInTime(t *testing.T) {
	s := startStack(t)
	box := s.createResource(t, s.gatewayID, "box", "ssh", s.sshConfigOf(t), s.target.Password, false)
	p := s.support(t)
	_, err := s.api.acc.CreateBinding(t.Context(), connect.NewRequest(&werbotv1.CreateBindingRequest{
		SubjectType: "user", SubjectId: p.user.String(), ResourceId: box.String()}))
	require.NoError(t, err)
	srv := s.sshReady(t, "srv") // the binding has reached the gateway too

	end := s.endsIn(t, p, 5*time.Second)
	w := dialWSAs(t, s.url, p.hc, "/api/terminal?resource=box&cols=100&rows=30")
	w.send("echo hi\r")
	w.expect("echo hi")
	sid := s.liveSession(t, "web", box)
	w.closeStatus()
	assert.Contains(t, w.out.String(), "Session closed: support access ended")
	endedAt, reason := s.sessionEndOf(t, sid)
	assert.Equal(t, "support_access", reason)
	// a little before the end at most: the gateway counts from before its call
	assert.WithinDuration(t, end, endedAt, terminateWithin)

	all, marked := s.marked(t, p, "resource.host_key.pin", box)
	assert.Equal(t, []int{1, 1}, []int{all, marked}, "pinned by support")
	all, marked = s.marked(t, p, "resource.host_key.pin", srv)
	assert.Equal(t, []int{1, 0}, []int{all, marked}, "pinned by alice")
}

// supportEdge is a pool of alice's organization with two instances without a gateway
// process, and what they report about.
type supportEdge struct {
	own, other enrolled
	far, jira  uuid.UUID
}

func (s *stack) supportEdge(t *testing.T) supportEdge {
	t.Helper()
	pool, err := s.api.gws.CreateGateway(t.Context(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	gw := pool.Msg.GetGateway().GetId()
	tok, err := s.api.gws.CreateJoinToken(t.Context(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: gw, MaxUses: 2}))
	require.NoError(t, err)
	svc := werbotv1connect.NewGatewayEnrollServiceClient(http.DefaultClient, s.url)
	return supportEdge{own: enroll(t, svc, tok.Msg.GetToken()), other: enroll(t, svc, tok.Msg.GetToken()),
		far:  s.createResource(t, uuid.MustParse(gw), "far", "ssh", s.sshConfigOf(t), "", false),
		jira: s.createResource(t, uuid.MustParse(gw), "jira", "mcp", &mcpv1.Config{Url: "https://jira.example.test/mcp"}, "", false)}
}

// started is a new session of user on resource, served by the instance of g.
func (g enrolled) started(t *testing.T, user string, resource uuid.UUID, kind string) string {
	t.Helper()
	res, err := g.client.StartSession(t.Context(), connect.NewRequest(&gatewayv1.StartSessionRequest{
		UserId: user, ResourceId: resource.String(), ClientIp: "203.0.113.7", Kind: kind, Target: "jira:443"}))
	require.NoError(t, err)
	return res.Msg.GetSessionId()
}

// TestSupportPinAndToolEventsMarked: the events of a new host key and of a changed tool
// have the mark of support when the gateway names a session of support that it serves.
// A session of another instance or organization refuses the report and changes nothing.
// Without a session, as an older gateway reports, and with one of a member there is no mark.
func TestSupportPinAndToolEventsMarked(t *testing.T) {
	s := startStack(t)
	e, p := s.supportEdge(t), s.support(t)
	s.bindSupport(t, p, e.far)
	s.bindSupport(t, p, e.jira)
	b := dbtest.Seed(t, s.pool)
	eventsOfB := func() int { return s.count(t, "SELECT count(*) FROM audit_event WHERE org_id = $1", b.OrgID) }
	ofB, beforeB := b.StartSession(t, s.pool, b.OwnerID).String(), eventsOfB()

	key := newSigner(t).PublicKey().Marshal()
	var version byte
	reports := map[string]struct {
		resource     uuid.UUID
		kind, action string
		first        int // events of the first report
		reset        func()
		send         func(ctx context.Context, session string) error
	}{
		"host key": {e.far, "terminal", "resource.host_key.pin", 1, func() {
			_, err := s.sys.Exec(t.Context(), "DELETE FROM resource_host_key WHERE resource_id = $1", e.far)
			require.NoError(t, err)
		}, func(ctx context.Context, session string) error {
			_, err := e.own.client.PinHostKey(ctx, connect.NewRequest(&gatewayv1.PinHostKeyRequest{
				ResourceId: e.far.String(), Alg: gossh.KeyAlgoED25519, PublicKey: key, SessionId: session}))
			return err
		}},
		"tool": {e.jira, "stream", "mcp.tool.changed", 0, func() { version++ }, func(ctx context.Context, session string) error {
			sum := sha256.Sum256([]byte{version})
			_, err := e.own.client.ReportMCPTools(ctx, connect.NewRequest(&gatewayv1.ReportMCPToolsRequest{ResourceId: e.jira.String(), SessionId: session,
				Tools: []*gatewayv1.MCPTool{{Name: "search", Hash: sum[:], Description: "d", InputSchemaJson: `{"type":"object"}`}}}))
			return err
		}},
	}
	for name, r := range reports {
		t.Run(name, func(t *testing.T) {
			var all, marked int
			report := func(session string, want connect.Code, events, marks int) {
				t.Helper()
				r.reset()
				err := r.send(t.Context(), session)
				if want == 0 {
					require.NoError(t, err)
				} else {
					assert.Equal(t, want, connect.CodeOf(err))
				}
				a, m := s.marked(t, p, r.action, r.resource)
				assert.Equal(t, []int{events, marks}, []int{a - all, m - marked})
				all, marked = a, m
			}
			report("", 0, r.first, 0)
			report("", 0, 1, 0)
			report(e.own.started(t, p.user.String(), r.resource, r.kind), 0, 1, 1)
			report(e.own.started(t, s.alice, r.resource, r.kind), 0, 1, 0)
			report(e.other.started(t, p.user.String(), r.resource, r.kind), connect.CodeNotFound, 0, 0)
			report(ofB, connect.CodeNotFound, 0, 0)
			report("no-id", connect.CodeInvalidArgument, 0, 0)
		})
	}
	assert.Equal(t, beforeB, eventsOfB())
}
