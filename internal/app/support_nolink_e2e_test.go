//go:build unix

package app

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

const (
	// staleAfter is what the documentation promises (gateway.StaleAfter).
	staleAfter = 60 * time.Second
	// staleSweep is how late the gateway notices that its policy is stale (sweepEvery).
	staleSweep = 5 * time.Second
	// silentLink is how late it notices a link on which nothing arrives any more: a
	// ping after 15 seconds of silence, and 10 seconds for its answer (newTransport).
	silentLink = 25 * time.Second
	// knownEnd is the end of the access that a gateway in best_effort knows: later than
	// strict allows, so that the two differ.
	knownEnd = staleAfter + 2*staleSweep
)

// noLink is a customer with the lock mode mode, and an access of sam to it.
type noLink struct {
	*supportE2E
	access supportPerson
}

func startNoLink(t *testing.T, mode string) noLink {
	t.Helper()
	s := startSupportE2E(t)
	s.exec(t, "UPDATE org_setting SET lock_mode = $2 WHERE org_id = $1", s.customer.ID, mode)
	return noLink{s, s.granted(t)}
}

// lost is a shell of sam through a gateway of its own, and how the link of that is lost.
type lost struct {
	addr        string
	shell       *consoleClient
	link        *cutProxy
	least, most time.Duration // after the loss the shell ends
	why         string        // what the gateway says, "" for nothing
}

func (n noLink) behind(t *testing.T) lost {
	t.Helper()
	tok, err := n.st.api.gws.CreateJoinToken(t.Context(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: n.st.gatewayID.String(), MaxUses: 1}))
	require.NoError(t, err)
	n.st.token = tok.Msg.GetToken()
	addr, link := n.st.gatewayBehind(t)
	return lost{addr: addr, shell: n.ssh(t, addr), link: link}
}

// TestE2ESupportGatewayWithoutLink: a gateway that has lost its link learns nothing of a
// revoke. With the lock mode strict it ends the session of support staleAfter after it
// noticed the loss, at once when the connection closes and within silentLink when nothing
// arrives any more. With best_effort the session goes on until the end of the access that
// the gateway knows since its start. The limits are constants of the product, so the test
// waits for them once, for all of them together.
func TestE2ESupportGatewayWithoutLink(t *testing.T) {
	strict, best := startNoLink(t, "strict"), startNoLink(t, "best_effort")
	defer strict.untouched(t, strict.home, strict.other.ID)()
	defer best.untouched(t, best.home, best.other.ID)()
	closed, silent := strict.behind(t), strict.behind(t)
	end := best.shorten(t, best.access.request, knownEnd)
	known := best.behind(t)
	alice := consoleAs(t, best.st, known.addr, "alice+box", best.st.key)

	start := time.Now()
	closed.link.down()
	silent.link.silent.Store(true)
	known.link.down()
	for _, n := range []noLink{strict, best} {
		n.ok(t, n.owner, revokeSupport, byID(n.access.request))
		assert.Equal(t, "revoked", n.status(t, n.access.request))
	}
	left := time.Until(end)
	closed.least, closed.most, closed.why = staleAfter, staleAfter+staleSweep+terminateWithin, ""
	silent.least, silent.most = staleAfter, staleAfter+silentLink+staleSweep+terminateWithin
	known.least, known.most, known.why = left-terminateWithin, left+terminateWithin, "Session closed: support access ended"

	type result struct {
		name  string
		after time.Duration
	}
	links := map[string]lost{"strict, closed": closed, "strict, silent": silent, "best_effort, closed": known}
	results := make(chan result, len(links))
	for name, l := range links {
		go func() { _ = l.shell.sess.Wait(); results <- result{name, time.Since(start)} }()
	}
	busy := time.NewTicker(10 * time.Second) // the gateways of the tests end a session that is idle for a minute
	defer busy.Stop()
	for open := len(links); open > 0; {
		select {
		case <-busy.C:
			alice.echoes("goes-on") // best_effort: only support has an end
			for _, l := range links {
				_, _ = l.shell.stdin.Write([]byte("busy\r"))
			}
		case r := <-results:
			open--
			l := links[r.name]
			t.Logf("%s: the shell ended after %v (at least %v, at most %v): %q", r.name, r.after.Round(100*time.Millisecond), l.least.Round(time.Second), l.most.Round(time.Second), l.shell.out.String())
			assert.GreaterOrEqual(t, r.after, l.least, r.name)
			assert.LessOrEqual(t, r.after, l.most, r.name)
			if l.why == "" { // a policy that is too old ends without a text, an idle session with one
				assert.NotContains(t, l.shell.out.String(), "Session closed", r.name)
			} else {
				assert.Contains(t, l.shell.out.String(), l.why, r.name)
			}
		case <-time.After(silent.most + 10*time.Second - time.Since(start)):
			t.Fatal("a shell of support is still open")
		}
	}
	alice.echoes("at-the-end")
	silent.link.down() // else its gateway waits for answers when it stops
}

// TestE2ESupportLinkBack: with best_effort a session of support goes on while the revoke
// cannot reach the gateway, and ends when the link is back.
func TestE2ESupportLinkBack(t *testing.T) {
	n := startNoLink(t, "best_effort")
	defer n.untouched(t, n.home, n.other.ID)()
	l := n.behind(t)
	live := n.st.liveSession(t, "ssh", n.box)
	alice := consoleAs(t, n.st, l.addr, "alice+box", n.st.key)

	l.link.silent.Store(true)
	n.ok(t, n.owner, revokeSupport, byID(n.access.request))
	for range 3 {
		time.Sleep(terminateWithin) // three times as long as a revoke needs over a link
		l.shell.echoes("still-here")
	}
	back := time.Now()
	l.link.silent.Store(false)
	closedWithin(t, l.shell.sess.Wait, silentLink+settle) // at the latest the ping finds the gap in the stream
	t.Logf("the shell ended %v after the link was back", time.Since(back).Round(100*time.Millisecond))
	_, reason := n.st.sessionEndOf(t, live)
	assert.Contains(t, []string{"access_revoked", "terminated"}, reason, "by the new policy or the revoke, whichever comes first")
	alice.echoes("goes-on")
}
