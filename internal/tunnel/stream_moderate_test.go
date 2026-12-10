package tunnel

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// Stream carries moderator frames both ways: a gateway's event reaches Read
// as its command, Command reaches the gateway as a moderator frame; a frame
// whose reason is over 256 characters ends the stream (validation).
func TestTunnelStreamCarriesModerator(t *testing.T) {
	b, rt := newRealtimeBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	st := dialStream(t, g, openFrame(uuid.NewString()))
	c := rt.nextBridge(t)

	event := &gatewayv1.ModeratorCommand{Type: "joined", User: "bob", Moderators: 2, State: "running"}
	sendModerator(t, st, event)
	if data, cols, _, cmd, err := c.p.Read(); err != nil || data != nil || cols != 0 || !proto.Equal(cmd, event) {
		t.Fatalf("Read = %q, %d, %v, %v; want the event", data, cols, cmd, err)
	}
	pause := &gatewayv1.ModeratorCommand{Type: "pause", Reason: "x"}
	if err := c.p.Command(pause); err != nil {
		t.Fatal(err)
	}
	if m, err := st.Receive(); err != nil || !proto.Equal(m.GetFrame().GetModerator(), pause) {
		t.Fatalf("Receive = %v, %v; want the pause command", m, err)
	}

	sendModerator(t, st, &gatewayv1.ModeratorCommand{Type: "paused", Reason: strings.Repeat("é", 257)})
	_, _, _, cmd, err := c.p.Read()
	if err == nil {
		t.Fatalf("Read of an over-long reason = %v; want the stream to fail", cmd)
	}
	c.done <- err
}

// sendModerator sends m as the gateway's moderator frame on st.
func sendModerator(t *testing.T, st *streamClient, m *gatewayv1.ModeratorCommand) {
	t.Helper()
	if err := st.Send(&gatewayv1.StreamRequest{Frame: &gatewayv1.StreamFrame{Frame: &gatewayv1.StreamFrame_Moderator{Moderator: m}}}); err != nil {
		t.Fatal(err)
	}
}
