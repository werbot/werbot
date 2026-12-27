package gateway

import (
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/sshdgram"
)

const (
	usualText = "Gateway is not ready, try again later"
	heldText  = "Werbot is waiting for its operator to confirm this installation, contact your administrator"
	cutLine   = "Session closed: " + heldText + "\r\n"
)

// hold makes the server refuse the tunnel until its installation is confirmed.
func (f *fakeControl) hold() { f.with(func(f *fakeControl) { f.held = true }) }

// newSessions opens a session of each kind without a tunnel and returns what the user reads.
func newSessions(t *testing.T, e *sshEnv) map[string]string {
	t.Helper()
	got := map[string]string{}
	c := e.client(t, "alice+pg")
	for name, cmd := range map[string]string{"terminal": "", "command": "uptime"} {
		out, code := run(t, c, cmd == "", cmd)
		require.Equal(t, 1, code, name)
		got[name] = out
	}
	menu, code := run(t, e.client(t, "alice"), true, "")
	require.Equal(t, 1, code)
	got["menu"] = menu
	out, sftp, code := sftpSubsystem(t, c)
	require.Equal(t, 1, code)
	require.Empty(t, out, "stdout is the protocol")
	got["sftp"] = sftp
	for name, typ := range map[string]string{"tcp": "direct-tcpip", "udp": sshdgram.ChannelType} {
		_, _, err := c.OpenChannel(typ, gossh.Marshal(sshdgram.OpenData{Host: "10.0.0.5", Port: 5432, OriginAddr: "127.0.0.1", OriginPort: 40000}))
		var refused *gossh.OpenChannelError
		require.ErrorAs(t, err, &refused, name)
		require.Equal(t, gossh.Prohibited, refused.Reason, name)
		got[name] = refused.Message + "\r\n"
	}
	ok, info, err := c.SendRequest(sshdgram.ResourceRequest, true, nil)
	require.NoError(t, err)
	require.False(t, ok)
	got["resource"] = string(info) + "\r\n"
	return got
}

// While the server is held a user reads why in place of a session, whether the tunnel
// was lost before the login or after it. Any other outage keeps its own text.
func TestHeldTextSSH(t *testing.T) {
	for name, lose := range map[string]func(f *fakeControl){
		"after the login":  func(f *fakeControl) { f.connected = false },
		"before the login": func(f *fakeControl) { f.connected, f.authErr = false, connect.NewError(connect.CodeUnavailable, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newSSHEnv(t, Config{})
			e.withPortResources(t)
			e.f.with(lose)
			for _, held := range []bool{true, false} {
				want := usualText
				if held {
					want = heldText
				}
				e.f.with(func(f *fakeControl) { f.held = held })
				for kind, got := range newSessions(t, e) {
					assert.Equal(t, want+"\r\n", got, "%s, held: %t", kind, held)
				}
			}
			assert.Zero(t, e.startCalls())
			assert.Contains(t, e.metrics(t), `werbot_gateway_sessions_rejected_total{reason="not_ready"} 12`, "the refusals of a held server count too")
		})
	}
}

func unavailable(text string) error {
	return connect.NewError(connect.CodeUnavailable, errors.New(text))
}

// The gateway takes the text from the refusal of the tunnel and forgets it with any other
// error and with the next snapshot, also one that does not compile. It never takes another
// text from the server.
func TestHeldTextForgottenAfterSnapshot(t *testing.T) {
	answers := make(chan error)
	e := newTunnelEnv(t, func(int) attempt {
		if err := <-answers; err != nil {
			return attempt{reject: err}
		}
		return attempt{snap: testSnap("v1")}
	}, time.Hour)
	e.c.backoffMin, e.c.backoffMax = time.Millisecond, time.Millisecond
	e.run(t, nil)
	t.Cleanup(func() { close(answers) })

	for _, err := range []error{unavailable("boom"), connect.NewError(connect.CodeInternal, errors.New(heldText))} {
		answers <- err
		require.Never(t, e.c.Held, 50*time.Millisecond, time.Millisecond, "%v", err)
	}
	held := func() bool { return e.c.Held() }
	answers <- unavailable(heldText)
	require.Eventually(t, held, 2*time.Second, time.Millisecond)
	answers <- unavailable("shutdown")
	require.Eventually(t, func() bool { return !held() }, 2*time.Second, time.Millisecond, "another error")
	answers <- unavailable(heldText)
	require.Eventually(t, held, 2*time.Second, time.Millisecond)
	answers <- nil
	require.Eventually(t, func() bool { return !held() && e.c.Connected() }, 2*time.Second, time.Millisecond, "a snapshot")
	e.f.kill <- unavailable(heldText)
	require.Eventually(t, held, 2*time.Second, time.Millisecond)
}

// A gateway asks a held server again within seconds while a confirmation still keeps the
// open sessions, later at the usual pace.
func TestHeldAsksAgain(t *testing.T) {
	const usual = 30 * time.Second
	for _, c := range []struct {
		held       bool
		down, want time.Duration
	}{
		{true, 0, 5 * time.Second}, {true, StaleAfter - 5*time.Second, 5 * time.Second}, {true, StaleAfter, usual}, {false, 0, usual},
	} {
		client := &tunnelClient{backoffMax: usual}
		client.downAt.Store(new(time.Now().Add(-c.down)))
		client.held.Store(c.held)
		assert.Equal(t, c.want, client.longestPause(), "held: %t, down for %s", c.held, c.down)
	}
}

// outage is a loss of the tunnel: what the server does until it is back.
type outage struct {
	mode string // the lock_mode of the organization
	held bool
	at50 func(f *fakeControl) // what changes 50 s later; nil: nothing
}

// run loses the tunnel under a command and a terminal and requires that both end with
// policy_stale 60 to 65 s later, or without ends that both go on.
func (o outage) run(t *testing.T, ends bool) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t, 10)
		start := time.Now()
		e.f.setPolicy(e.jitPolicy(t, "v1", until(start.Unix()+86400, 0), nil, o.mode))
		startSweeper(t, e.p)
		exec := e.open(t, "blocker", KindExec)
		e.runBlocker(t, exec)
		terminal := e.open(t, "blocker", KindTerminal)
		client, _ := e.runTerminal(t, terminal)
		go func() { _, _ = io.Copy(io.Discard, client) }()

		e.f.lose()
		e.f.with(func(f *fakeControl) { f.held = o.held })
		sleepUntil(start, 50*time.Second)
		if o.at50 != nil {
			o.at50(e.f)
		}
		sleepUntil(start, 60*time.Second-time.Millisecond)
		require.Empty(t, e.endedWith(exec.ID))
		require.Empty(t, e.endedWith(terminal.ID))
		sleepUntil(start, 65*time.Second+time.Millisecond)
		var want []string
		if ends {
			want = []string{"policy_stale"}
		} else {
			time.Sleep(10 * time.Minute)
		}
		require.Equal(t, want, e.endedWith(exec.ID))
		require.Equal(t, want, e.endedWith(terminal.ID))
	})
}

// A held server ends the open sessions as a strict organization does, with every lock_mode.
func TestHeldEndsOpenSessions(t *testing.T) {
	for _, mode := range []string{"", "best_effort", "strict"} {
		t.Run("lock_mode "+mode, func(t *testing.T) { outage{mode: mode, held: true}.run(t, true) })
	}
}

// An outage that is no hold follows the lock_mode as before. A confirmation within the
// minute keeps the sessions, and so does a hold that turned into another outage.
func TestOutageKeepsOpenSessions(t *testing.T) {
	forget := func(f *fakeControl) { f.with(func(f *fakeControl) { f.held = false }) }
	confirm := func(f *fakeControl) { f.reconnect(); forget(f) }
	for name, o := range map[string]outage{
		"best_effort":                 {"best_effort", false, nil},
		"confirmed, best_effort":      {"best_effort", true, confirm},
		"confirmed, strict":           {"strict", true, confirm},
		"then an outage, best_effort": {"best_effort", true, forget},
	} {
		t.Run(name, func(t *testing.T) { o.run(t, false) })
	}
	t.Run("strict", func(t *testing.T) { outage{mode: "strict"}.run(t, true) })
}
