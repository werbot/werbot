//go:build unix

package app

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// moderator adds bob, an admin of alice's organization, signs him in with
// a TOTP factor passed just now (ModerateSession needs a fresh MFA) and
// returns his browser client.
func (s *stack) moderator(t *testing.T) *http.Client {
	t.Helper()
	s.addAdmin(t, "bob")
	c := login(t, s.url, "bob@example.com")
	secret := enrollTOTP(t, c)
	stepUp(t, c, totpAt(t, secret, 0))
	return c.hc
}

// moderate gets bob (hc) a moderate ticket of session sid from the server
// at api and opens the moderator WebSocket with it on the server at ws.
func moderate(t *testing.T, api, ws string, hc *http.Client, sid uuid.UUID) *wsConn {
	t.Helper()
	res, err := werbotv1connect.NewSessionServiceClient(hc, api).ModerateSession(context.Background(),
		connect.NewRequest(&werbotv1.ModerateSessionRequest{Id: sid.String()}))
	require.NoError(t, err)
	return dialWSAs(t, ws, hc, "/api/sessions/"+sid.String()+"/moderate?ticket="+res.Msg.GetTicketId())
}

// command sends a moderator's browser command.
func (c *wsConn) command(js string) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wsWait)
	defer cancel()
	require.NoError(c.t, c.conn.Write(ctx, websocket.MessageText, []byte(js)))
}

// expectEvent waits for a moderation event of type event.
func (c *wsConn) expectEvent(event string) {
	c.t.Helper()
	require.Eventually(c.t, func() bool { return strings.Contains(c.text.String(), `"event":"`+event+`"`) }, wsWait, 10*time.Millisecond,
		"text frames: %q", c.text.String())
}

// gatedTerminal opens alice's web terminal on the gated resource, which
// waits for a moderator, and returns it with its session.
func gatedTerminal(t *testing.T, s *stack, gated uuid.UUID) (*wsConn, uuid.UUID) {
	t.Helper()
	w := dialWS(t, s, "/api/terminal?resource="+tgatePrefix+"&cols=100&rows=30")
	w.expect(tgateWait)
	return w, s.liveSession(t, "web", gated)
}

// TestE2EGatedWebTerminal: a web terminal on a gated resource shows the
// gate's wait; what alice types meanwhile does not reach the target. Bob
// joins as a moderator (fresh MFA, moderate ticket, WebSocket), the gate
// starts the session, alice's input reaches the target and both see its
// output.
func TestE2EGatedWebTerminal(t *testing.T) {
	s, _, gated, _ := gatedStack(t)
	bob := s.moderator(t)
	for len(s.target.Events) > 0 {
		<-s.target.Events
	}
	w, sid := gatedTerminal(t, s, gated)
	w.send("echo hi\r")
	select {
	case ev := <-s.target.Events:
		t.Fatalf("the target was reached before a moderator joined: %s", ev)
	case <-time.After(300 * time.Millisecond):
	}

	m := moderate(t, s.url, s.url, bob, sid)
	m.expectEvent("joined")
	w.expect("echo hi")
	m.expect("echo hi")
	assert.Contains(t, <-s.target.Events, "pty:", "the target session opened only now")
}

// TestE2EGatedPauseResumeTerminate: bob pauses the session (alice reads
// "Session paused: <reason>" and her input waits), resumes it (the input
// runs) and ends it: alice reads "Session closed: terminated by moderator",
// the session ends terminated and bob's WebSocket closes normally.
func TestE2EGatedPauseResumeTerminate(t *testing.T) {
	s, _, gated, _ := gatedStack(t)
	bob := s.moderator(t)
	w, sid := gatedTerminal(t, s, gated)
	m := moderate(t, s.url, s.url, bob, sid)
	m.expectEvent("joined")
	w.send("echo one\r")
	w.expect("echo one")

	m.command(`{"type":"pause","reason":"check"}`)
	w.expect("Session paused: check")
	m.expectEvent("paused")
	w.send("echo held\r")
	assert.Never(t, func() bool { return strings.Contains(w.out.String()[w.read:], "held") }, 300*time.Millisecond, 20*time.Millisecond,
		"the input waits while paused")
	m.command(`{"type":"resume"}`)
	w.expect("Session resumed")
	w.expect("echo held")

	m.command(`{"type":"terminate","reason":"done"}`)
	w.expect("Session closed: " + tgateEnd)
	code, _ := m.closeStatus()
	assert.Equal(t, websocket.StatusNormalClosure, code)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var reason string
		require.NoError(c, s.sys.QueryRow(context.Background(), "SELECT coalesce(end_reason, '') FROM session WHERE id = $1", sid).Scan(&reason))
		assert.Equal(c, "terminated", reason)
	}, settle, 100*time.Millisecond)
}

// TestE2EModerateAcrossReplicas: bob gets the moderate ticket from replica
// A and opens the moderator WebSocket on replica B: the ticket follows him
// there and the stream works both ways.
func TestE2EModerateAcrossReplicas(t *testing.T) {
	s, _, gated, dbURL := gatedStack(t)
	b := startReplicaOf(t, dbURL, s.url)
	bob := s.moderator(t)
	w, sid := gatedTerminal(t, s, gated)

	m := moderate(t, s.url, b.api, bob, sid)
	m.expectEvent("joined")
	w.send("echo across\r")
	w.expect("echo across")
	m.expect("echo across")
	m.command(`{"type":"pause","reason":"via B"}`)
	w.expect("Session paused: via B")
}

// TestE2EGatedPostgres: a PostgreSQL client asking for protocol 3.2 on a
// gated database resource gets, in this order, the protocol downgrade, its
// login accepted and the gate's wait as a NOTICE; once bob joins, the rest
// of the start follows (no second AuthenticationOk), COPY is refused with
// 42501 without any copy reply and the session goes on.
func TestE2EGatedPostgres(t *testing.T) {
	s, _, _, _ := gatedStack(t)
	_, pgURL := dbtest.New(t)
	pc, err := pgconn.ParseConfig(pgURL)
	require.NoError(t, err)
	local := uuid.MustParse(localPool(t, s.api.gws, 1, 15*time.Second).GetId())
	name := tgatePrefix + "pg"
	cfg := &postgresv1.Config{Host: "127.0.0.1", Port: uint32(pc.Port), Database: pc.Database, Username: pc.User, Sslmode: "disable"}
	res := s.createResource(t, local, name, "postgres", cfg, pc.Password, true)
	s.resourceReady(t, name)
	bob := s.moderator(t)

	c, _, err := s.dial(s.gwSSH, "alice+"+name, s.key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	nc, err := c.Dial("tcp", name+":"+strconv.Itoa(int(pc.Port)))
	require.NoError(t, err)
	f := pgproto3.NewFrontend(nc, nc)
	f.Send(&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersion32,
		Parameters: map[string]string{"user": "alice", "database": pc.Database, "_pq_.x": "1"}})
	require.NoError(t, f.Flush())
	assert.Equal(t, []string{"NegotiateProtocolVersion", "AuthenticationOk", "NoticeResponse werbot: " + tgateWait},
		pgReplies(t, nc, f, "NoticeResponse"), "before a moderator joins")

	var sid uuid.UUID
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.NoError(c, s.sys.QueryRow(context.Background(),
			"SELECT id FROM session WHERE resource_id = $1 AND ended_at IS NULL", res).Scan(&sid))
	}, wsWait, 50*time.Millisecond)
	moderate(t, s.url, s.url, bob, sid).expectEvent("joined")
	rest := pgReplies(t, nc, f, "ReadyForQuery")
	assert.NotContains(t, rest, "AuthenticationOk")
	assert.NotContains(t, rest, "NegotiateProtocolVersion")
	assert.Equal(t, []string{"BackendKeyData", "ReadyForQuery"}, rest[len(rest)-2:])

	f.Send(&pgproto3.Query{String: "copy (select 1) to stdout"})
	require.NoError(t, f.Flush())
	assert.Equal(t, []string{"ErrorResponse 42501 werbot: COPY is not allowed in this session", "ReadyForQuery"},
		pgReplies(t, nc, f, "ReadyForQuery"), "no CopyOutResponse, no CopyData")
	f.Send(&pgproto3.Query{String: "select 1"})
	require.NoError(t, f.Flush())
	assert.Equal(t, []string{"RowDescription", "DataRow", "CommandComplete", "ReadyForQuery"}, pgReplies(t, nc, f, "ReadyForQuery"))
}

// pgReplies reads the replies of f on nc up to the first of type last:
// their types, a notice with its text and an error with its code and text.
// A reply that does not come within wsWait closes nc and fails the test.
func pgReplies(t *testing.T, nc net.Conn, f *pgproto3.Frontend, last string) []string {
	t.Helper()
	timer := time.AfterFunc(wsWait, func() { _ = nc.Close() }) // an SSH channel has no deadlines
	defer timer.Stop()
	var out []string
	for {
		m, err := f.Receive()
		require.NoError(t, err)
		typ := strings.TrimPrefix(fmt.Sprintf("%T", m), "*pgproto3.")
		switch m := m.(type) {
		case *pgproto3.NoticeResponse:
			out = append(out, typ+" "+m.Message)
		case *pgproto3.ErrorResponse:
			out = append(out, typ+" "+m.Code+" "+m.Message)
		default:
			out = append(out, typ)
		}
		if typ == last {
			return out
		}
	}
}
