package relay

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestModerateClaimsTicket: a moderate ticket issued on replica A opens a
// WebSocket on replica B: B claims it for itself, then announces it to the
// gateway. Another user's claim closes 4004 and leaves the ticket as it
// was; a foreign Origin, an agent and a ticket that is not a UUID are
// refused before the upgrade with no claim.
func TestModerateClaimsTicket(t *testing.T) {
	var spy *spyTickets
	c := newCluster(t, 2, func(i int, r *Relay) {
		r.cfg.WebURL = webURL
		if i == 1 {
			spy = &spyTickets{fakeTickets: r.tickets.(*fakeTickets)}
			r.tickets = spy
		}
	})
	a, b := c.rs[0], c.rs[1]
	g := startGateway(t, c, b)
	session := uuid.New()
	srv := serveWS(t, b, &member)

	tk := c.tk.addModerate(member.UserID, session, a.ID())
	ws := mustDial(t, srv, moderatePath(session, tk.String()))
	assert.Equal(t, tk, take(t, g.ids), "the gateway hears the ticket")
	gw := peer(t, g)
	assert.Equal(t, []string{"moderate " + session.String() + " " + tk.String() + " " + b.ID().String()}, spy.list())
	require.NoError(t, gw.Close(ReasonClosed))
	code, _ := closed(t, ws)
	assert.Equal(t, websocket.StatusNormalClosure, code)

	other := principal.Principal{UserID: uuid.New(), OrgID: member.OrgID, Role: principal.RoleOwner}
	tk = c.tk.addModerate(member.UserID, session, a.ID())
	code, reason := closed(t, mustDial(t, serveWS(t, b, &other), moderatePath(session, tk.String())))
	assert.Equal(t, [2]any{websocket.StatusCode(4004), ReasonNotFound}, [2]any{code, reason}, "another user")
	assert.Equal(t, a.ID(), c.tk.target(tk), "the ticket stays addressed to A")

	calls := len(spy.list())
	assert.Equal(t, http.StatusForbidden, refused(t, srv, moderatePath(session, tk.String()), "https://evil.example"))
	assert.Equal(t, http.StatusForbidden, refused(t, serveWS(t, b, &agent), moderatePath(session, tk.String()), webURL))
	for _, q := range []string{"x", "", tk.String()[:35]} {
		assert.Equal(t, http.StatusBadRequest, refused(t, srv, moderatePath(session, q), webURL), q)
	}
	assert.Len(t, spy.list(), calls, "no claim before the upgrade")
	drained(t, a, b)
}

// TestModeratorCommandRemoteBridge: browser on one replica, gateway bridged
// on another: a moderator's text command reaches the gateway as a
// ModeratorCommand, a gateway event reaches the browser as moderation text,
// window sizes as resize text and output as binary.
func TestModeratorCommandRemoteBridge(t *testing.T) {
	c := newCluster(t, 3, func(_ int, r *Relay) { r.cfg.WebURL = webURL })
	b, bridge := c.rs[1], c.rs[2]
	g := startGateway(t, c, bridge)
	session := uuid.New()
	ws := mustDial(t, serveWS(t, b, &member), moderatePath(session, c.tk.addModerate(member.UserID, session, b.ID()).String()))
	gw := peer(t, g)

	send(t, ws, websocket.MessageText, `{"type":"pause","reason":"x"}`)
	assert.True(t, proto.Equal(&gatewayv1.ModeratorCommand{Type: "pause", Reason: "x"}, nextFrame(t, gw).cmd))

	require.NoError(t, gw.Command(&gatewayv1.ModeratorCommand{Type: "joined", User: "bob", Moderators: 2, State: "running"}))
	typ, msg := recv(t, ws)
	assert.Equal(t, websocket.MessageText, typ)
	assert.JSONEq(t, `{"type":"moderation","event":"joined","user":"bob","moderators":2,"state":"running","reason":""}`, msg)
	require.NoError(t, gw.Resize(132, 43))
	typ, msg = recv(t, ws)
	assert.Equal(t, websocket.MessageText, typ)
	assert.JSONEq(t, `{"type":"resize","cols":132,"rows":43}`, msg)
	require.NoError(t, gw.Write([]byte("out")))
	typ, msg = recv(t, ws)
	assert.Equal(t, [2]any{websocket.MessageBinary, "out"}, [2]any{typ, msg})

	require.NoError(t, ws.Close(websocket.StatusNormalClosure, ""))
	assert.Equal(t, ReasonClosed, readClose(t, gw))
	require.NoError(t, take(t, g.results))
	drained(t, b, bridge)
}

// TestModeratorTextRejected: invalid moderator text and binary messages
// reach the gateway as nothing and the connection lives: the next valid
// command is the first frame the gateway reads; a 256-character reason passes.
func TestModeratorTextRejected(t *testing.T) {
	c, _, g := wsRelay(t, nil)
	b := c.rs[0]
	session := uuid.New()
	ws := mustDial(t, serveWS(t, b, &member), moderatePath(session, c.tk.addModerate(member.UserID, session, b.ID()).String()))
	gw := peer(t, g)

	for _, m := range []string{`{"type":"start"}`, `{"type":"pause","reason":"` + strings.Repeat("é", 257) + `"}`,
		`{"type":"pause","type":"resume"}`, `{"type":"pause","reason":"` + strings.Repeat("a", 2<<10) + `"}`,
		`{"type":"pause","user":"alice"}`, `{"type":"pause","reason":1}`, `{"type":"pause"} {}`, `[]`, `{`,
		`{"type":"pause"}x`, `{"type":"pause"}]`, `{"type":"pause"}}`, `{"type":"pause"}"`,
		padded(`{"type":"pause"}`, maxModeratorText+1)} {
		send(t, ws, websocket.MessageText, m)
	}
	send(t, ws, websocket.MessageBinary, `{"type":"terminate"}`)
	send(t, ws, websocket.MessageText, padded(`{"type":"resume","reason":"`+strings.Repeat("é", 256)+`"}`, maxModeratorText))
	f := nextFrame(t, gw)
	require.NotNil(t, f.cmd, "the connection lives")
	assert.Equal(t, "resume", f.cmd.GetType(), "nothing invalid reached the gateway first")
	assert.Equal(t, strings.Repeat("é", 256), f.cmd.GetReason())

	require.NoError(t, ws.Close(websocket.StatusNormalClosure, ""))
	assert.Equal(t, ReasonClosed, readClose(t, gw))
	drained(t, b)
}

// TestLiveIgnoresModeratorText: a live view sends no moderator command and
// gets no moderation event; output still passes.
func TestLiveIgnoresModeratorText(t *testing.T) {
	c, _, g := wsRelay(t, nil)
	b := c.rs[0]
	ws := mustDial(t, serveWS(t, b, &member), live)
	gw := peer(t, g)

	send(t, ws, websocket.MessageText, `{"type":"pause","reason":"x"}`)
	select {
	case f := <-gw.in:
		t.Fatalf("live view forwarded a moderator command: %+v", f)
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, gw.Command(&gatewayv1.ModeratorCommand{Type: "joined", User: "bob"}))
	require.NoError(t, gw.Write([]byte("out")))
	typ, msg := recv(t, ws)
	assert.Equal(t, [2]any{websocket.MessageBinary, "out"}, [2]any{typ, msg}, "the event is dropped")

	require.NoError(t, ws.Close(websocket.StatusNormalClosure, ""))
	assert.Equal(t, ReasonClosed, readClose(t, gw))
	drained(t, b)
}

// padded is the JSON object obj padded with whitespace before its closing
// brace to n bytes.
func padded(obj string, n int) string {
	return obj[:len(obj)-1] + strings.Repeat(" ", n-len(obj)) + "}"
}
