package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// moderateTicket is a moderate ticket for session id.
func moderateTicket(id uuid.UUID) WebTicket {
	return WebTicket{Mode: "moderate", SessionID: id, ClientIP: browserIP}
}

// listenGate starts its session and hands every event to got as text.
func listenGate(got chan<- string) func(context.Context, sdkgw.GateControl) error {
	return func(_ context.Context, ctl sdkgw.GateControl) error {
		ctl.Start()
		for e := range ctl.Events() {
			got <- fmt.Sprintf("%s %s %s", e.Type, e.Login, e.Reason)
		}
		return nil
	}
}

// moderatedWeb is a web front on a running echo terminal whose gate hands
// its events to got; streams it opens come from as.
func moderatedWeb(t *testing.T, as User) (w *webEnv, s *Session, client net.Conn, done <-chan struct{}, got chan string) {
	t.Helper()
	got = make(chan string, 16)
	e, _ := newGateEnv(t, &testGate{on: "echo", admit: listenGate(got)})
	w = serveWeb(t, e)
	s, client, done = runGated(t, e, "echo")
	readText(t, client, "win=80x24\n")
	synctest.Wait() // recorded as well
	w.ctl.mu.Lock()
	w.ctl.user = as
	w.ctl.mu.Unlock()
	return w, s, client, done, got
}

// shown is the Control events st got as text.
func shown(st *fakeStream) []string {
	var out []string
	for _, c := range st.commands() {
		out = append(out, show(ObserveEvent{Control: c}))
	}
	return out
}

func TestWebFrontModerateMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, s, client, done, got := moderatedWeb(t, bob)
		terminate := &gatewayv1.ModeratorCommand{Type: "terminate", Reason: "stop"}

		mod := w.open(t, moderateTicket(s.ID))
		synctest.Wait()
		assert.Equal(t, "joined bob ", <-got)
		assert.Equal(t, []string{"state user= reason= state=running n=1", "joined user=bob reason= state=running n=1"}, shown(mod))
		assert.Equal(t, []Window{{120, 40}}, mod.windows(), "the recorded window")
		mod.in <- frame{cmd: &gatewayv1.ModeratorCommand{Type: "pause", Reason: "r"}}
		assert.Equal(t, "pause bob r", <-got)
		mod.in <- frame{cmd: &gatewayv1.ModeratorCommand{Type: "start"}} // invalid: nothing
		mod.in <- frame{err: errors.New("broken")}
		assert.Equal(t, "left bob ", <-got, "a moderator stream that ends leaves")

		again := w.open(t, moderateTicket(s.ID))
		synctest.Wait()
		assert.Equal(t, "joined bob ", <-got)
		again.in <- frame{cmd: terminate}
		assert.Equal(t, "terminate bob stop", <-got)
		w.p.active.Terminate(s.ID, "terminated")
		readText(t, client, "Session closed: terminated\r\n")
		<-done
		assert.Equal(t, "closed", again.closedWith(t), "the session ended")
	})
}

// TestObserverCannotCommand: an observe ticket never reaches Moderate: the
// moderator frames of its stream are dropped.
func TestObserverCannotCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, s, _, _, got := moderatedWeb(t, bob)
		pause := &gatewayv1.ModeratorCommand{Type: "pause", Reason: "r"}
		mod := w.open(t, moderateTicket(s.ID))
		mod.in <- frame{cmd: pause}
		assert.Equal(t, []string{"joined bob ", "pause bob r"}, []string{<-got, <-got}, "positive control")

		obs := w.open(t, observeTicket(s.ID))
		obs.in <- frame{cmd: pause}
		obs.in <- frame{cmd: &gatewayv1.ModeratorCommand{Type: "terminate"}}
		synctest.Wait()
		assert.Empty(t, got, "an observer cannot command")
		assert.Empty(t, obs.commands(), "nor gets the moderators' events")
		w.p.active.Terminate(s.ID, "terminated")
	})
}

func TestWebFrontModerateRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, s, _, _, got := moderatedWeb(t, bob)
		w.ctl.mu.Lock()
		w.ctl.user = w.f.user // the session's own user
		w.ctl.mu.Unlock()
		assert.Equal(t, "not_found", w.open(t, moderateTicket(s.ID)).closedWith(t), "the owner")
		assert.Equal(t, "not_found", w.open(t, moderateTicket(uuid.New())).closedWith(t), "unknown")
		assert.Empty(t, got)
		w.p.active.Terminate(s.ID, "terminated")
	})
}

// TestModeratorLimit: a session takes maxObservers moderators; one more is
// refused "limit" and its gates hear nothing of it.
func TestModeratorLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, s, _, _, got := moderatedWeb(t, bob)
		var first moderatorConn
		for i := range maxObservers {
			m, err := w.p.active.Moderate(s.ID, User{ID: uuid.New(), Login: fmt.Sprint("m", i)})
			require.NoError(t, err, "moderator %d", i)
			assert.Equal(t, fmt.Sprintf("joined m%d ", i), <-got)
			if i == 0 {
				first = m
			}
		}
		assert.Equal(t, "limit", w.open(t, moderateTicket(s.ID)).closedWith(t), "one over the cap")
		synctest.Wait()
		assert.Empty(t, got, "the gates heard no joined")

		first.Leave()
		assert.Equal(t, "left m0 ", <-got)
		mod := w.open(t, moderateTicket(s.ID))
		assert.Equal(t, "joined bob ", <-got, "a free place takes one again")
		w.p.active.Terminate(s.ID, "terminated")
		assert.Equal(t, "closed", mod.closedWith(t))
	})
}

func TestModeratorSeesTerminalOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, s, client, _, _ := moderatedWeb(t, bob)
		mod := w.open(t, moderateTicket(s.ID))
		synctest.Wait()
		go func() { _, _ = client.Write([]byte("hi")) }()
		readText(t, client, "hi")
		s.Recording.Resize(100, 30)
		synctest.Wait()
		assert.Equal(t, "hi", mod.output())
		assert.Equal(t, []Window{{120, 40}, {100, 30}}, mod.windows())

		mod.in <- frame{data: []byte("rm -rf /\r")}
		mod.in <- frame{cols: 10, rows: 10}
		silent(t, client, time.Second) // the session got no input from the moderator
		require.Equal(t, "hi", mod.output())
		w.p.active.Terminate(s.ID, "terminated")
		readText(t, client, "Session closed: terminated\r\n")
	})
}
