package gateway

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

const relayKind = gatewayv1.OpenStreamKind_OPEN_STREAM_KIND_RELAY

func TestRelayFrontServesSSH(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRelayEnv(t, newPipeEnv(t, 10))
		s := r.relay(t, relayIP)
		c := r.login(t, s, "alice+fake")
		out, code := run(t, c, false, "echo hi")
		require.Zero(t, code)
		assert.Equal(t, "fake:fake user=alice secret=s3cret-value kind=exec\n", out)
		synctest.Wait()
		r.f.with(func(f *fakeControl) {
			require.Len(t, f.ends, 1)
			assert.Equal(t, startArgs{Front: "ssh", Transport: "relay"}, withoutAuthAt(sessionAgent(f.ends[0].id)))
			require.Len(t, f.starts, 1)
			assert.Contains(t, f.starts[0], " "+relayIP, "StartSession gets the client's address")
			assert.Contains(t, f.authCalls, fp(r.key)+" "+relayIP, "AuthenticateUser gets the client's address")
		})
		assert.False(t, s.isClosed(), "the connection outlives its session")

		require.NoError(t, s.ctx.Err())
		require.NoError(t, c.Close())
		assert.Equal(t, "closed", s.closedWith(t))
		synctest.Wait()
		assert.ErrorIs(t, s.ctx.Err(), context.Canceled, "the stream ends with its connection")
	})
}

// withoutAuthAt is a without the time of the login.
func withoutAuthAt(a startArgs) startArgs {
	a.AuthAt = time.Time{}
	return a
}

func TestRelayHandshakeTimeout(t *testing.T) {
	const almost = time.Millisecond
	t.Run("no login", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRelayEnv(t, newPipeEnv(t, 10))
			s := r.relay(t, relayIP)
			s.in <- frame{data: []byte("SSH-2.0-silent\r\n")}
			time.Sleep(relayHandshakeTimeout - almost)
			synctest.Wait()
			assert.False(t, s.isClosed(), "open until the limit")
			time.Sleep(almost)
			synctest.Wait()
			assert.True(t, s.isClosed(), "closed at the limit")
			assert.Zero(t, r.startCalls())
		})
	})
	t.Run("tcp keeps its limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRelayEnv(t, newPipeEnv(t, 10))
			ln := newRelayListener() // its connections report no transport: tcp
			r.serve(t, ln)
			client, server := net.Pipe()
			require.True(t, ln.deliver(server))
			start := time.Now()
			buf := make([]byte, 256)
			for {
				if _, err := client.Read(buf); err != nil {
					break
				}
			}
			assert.Equal(t, 30*time.Second, time.Since(start))
		})
	})
	t.Run("after the key", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRelayEnv(t, newPipeEnv(t, 10))
			c := r.login(t, r.relay(t, relayIP), "alice+fake")
			time.Sleep(time.Hour)
			_, code := run(t, c, false, "uptime")
			assert.Zero(t, code, "a logged in client outlives the limit")
		})
	})
	t.Run("waiting for the second factor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, fm := mfaPipe(t, "any")
			fm.verify = func(code string) (bool, error) { return code == "123456", nil }
			r := newRelayEnv(t, e)
			slow := func(_, _ string, questions []string, _ []bool) ([]string, error) {
				if len(questions) == 0 {
					return nil, nil
				}
				time.Sleep(3 * relayHandshakeTimeout)
				return []string{"123456"}, nil
			}
			start := time.Now()
			r.login(t, r.relay(t, relayIP), "alice+blocker", gossh.PublicKeys(r.key), gossh.KeyboardInteractive(slow))
			assert.GreaterOrEqual(t, time.Since(start), 3*relayHandshakeTimeout)
		})
	})
}

// Expected: a request still on its way when the idle limit closes the
// connection starts no session; one that arrives before it does.
func TestRelayRequestInFlightAtClose(t *testing.T) {
	const idle, lag = time.Minute, 50 * time.Millisecond
	for _, tc := range []struct {
		name   string
		sentAt time.Duration
		starts int
	}{{"arrives before", idle - 2*lag, 1}, {"arrives after", idle - lag/2, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRelayEnv(t, newPipeEnv(t, 10))
				r.front.cfg.IdleTimeout = idle
				s := r.relay(t, relayIP)
				c := r.login(t, s, "alice+blocker")
				synctest.Wait()
				time.Sleep(tc.sentAt)
				s.lag.Store(int64(lag))
				go func() { _, _ = c.Dial("tcp", "blocker:80") }()
				time.Sleep(idle)
				synctest.Wait()
				assert.Equal(t, tc.starts, r.startCalls())
				assert.Equal(t, tc.starts == 0, s.isClosed(), "a session keeps the connection, none lets the limit close it")
			})
		})
	}
}

// Expected: the kind of the open_stream decides the input: a relay ticket never
// reaches the web input, any other kind never the SSH input, and a relayed
// stream without the client's address is not opened.
func TestRelayOpenDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRelayEnv(t, newPipeEnv(t, 10))
		s := r.relay(t, relayIP)
		_, code := run(t, r.login(t, s, "alice+fake"), false, "uptime")
		require.Zero(t, code)
		auths, opens := r.ctl.calls()
		assert.Zero(t, auths, "a relay ticket is not a web ticket")
		assert.Equal(t, 1, opens)

		for i, kind := range []gatewayv1.OpenStreamKind{gatewayv1.OpenStreamKind_OPEN_STREAM_KIND_UNSPECIFIED, 2} {
			r.announce(uuid.New(), kind, relayIP) // unknown to the web input: nothing opens
			synctest.Wait()
			auths, opens = r.ctl.calls()
			assert.Equal(t, i+1, auths, "kind %d is for the web input", kind)
			assert.Equal(t, 1, opens)
		}

		for i, ip := range []string{"", "x"} {
			ticket := uuid.New()
			r.announce(ticket, relayKind, ip)
			synctest.Wait()
			_, opens = r.ctl.calls()
			assert.Equal(t, 1, opens, "no stream without a client address: %q", ip)
			assert.Equal(t, i+1, strings.Count(r.log.String(), "relay: stream without a client address"))
			assert.NotContains(t, r.log.String(), ticket.String(), "ticket ids never reach the log")
		}
	})
}

func TestRelayTicketOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRelayEnv(t, newPipeEnv(t, 10))
		ticket := uuid.New()
		for range 2 { // two Connect streams of a reconnect deliver it
			r.announce(ticket, relayKind, relayIP)
		}
		synctest.Wait()
		_, opens := r.ctl.calls()
		assert.Equal(t, 1, opens)
		r.announce(uuid.New(), relayKind, relayIP)
		synctest.Wait()
		_, opens = r.ctl.calls()
		assert.Equal(t, 2, opens, "another ticket opens")
	})
}

func TestRelayQueueFull(t *testing.T) {
	logs := &syncBuffer{}
	f := newWebFront(nil, slog.New(slog.NewTextHandler(logs, nil))) // nothing takes the queue
	for range webQueue {
		f.enqueue(streamOpen{Ticket: uuid.New(), Kind: relayKind, ClientIP: browserIP})
	}
	assert.Empty(t, logs.String())
	f.enqueue(streamOpen{Ticket: uuid.New(), Kind: relayKind, ClientIP: browserIP}) // never blocks the tunnel
	assert.Len(t, f.opens, webQueue)
	assert.Contains(t, logs.String(), "web stream dropped")
}

func TestRelayDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRelayEnv(t, newPipeEnv(t, 10))
		active := r.relay(t, relayIP)
		sess, err := r.login(t, active, "alice+blocker").NewSession()
		require.NoError(t, err)
		require.NoError(t, sess.Start("wait"))
		synctest.Wait()
		ids := r.p.active.ids()
		require.Len(t, ids, 1)

		r.p.active.startDrain() // as serve: refuse, stop the inputs, drain
		r.stopFront()
		synctest.Wait()
		drained := make(chan struct{})
		go func() { defer close(drained); r.p.drain(time.Minute) }()
		synctest.Wait()
		assert.Equal(t, "error", r.relay(t, relayIP).closedWith(t), "no new connection during the drain")
		assert.False(t, active.isClosed(), "a running session gets the drain time")

		<-drained
		active.closedWith(t)
		assert.Equal(t, []string{"gateway_shutdown"}, r.endedWith(ids[0]))
	})
}

func TestRelayPolicyUsesClientIP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t, 10)
		e.f.setPolicy(compileTest(t, e.m, pipePolicies+`
forbid (principal, action, resource) when { context.ip.isInRange(ip("203.0.113.0/24")) };`, nil, res{"rfake", "fake", "fake"}))
		r := newRelayEnv(t, e)
		_, code := run(t, r.login(t, r.relay(t, "198.51.100.1"), "alice+fake"), false, "uptime")
		require.Zero(t, code, "an address outside the network")
		out, code := run(t, r.login(t, r.relay(t, relayIP), "alice+fake"), false, "uptime")
		assert.Equal(t, 1, code)
		assert.Equal(t, "Access denied\r\n", out)
		assert.Equal(t, 1, r.startCalls())
	})
}

func TestServeWiresRelay(t *testing.T) {
	e := newServeEnv(t, time.Second)
	pushMsg(t, e.tun, &gatewayv1.ConnectResponse{Msg: &gatewayv1.ConnectResponse_OpenStream{
		OpenStream: &gatewayv1.OpenStream{TicketId: uuid.NewString(), Kind: relayKind, ClientIp: relayIP}}})
	require.Eventually(t, func() bool {
		var got string
		e.tun.with(func(f *fakeTunnel) { got = string(f.rec.relayed) })
		return strings.HasPrefix(got, "SSH-2.0-Werbot_")
	}, 5*time.Second, 10*time.Millisecond, "the SSH server answers on a relayed stream")
}

func TestConnectorsReportRelay(t *testing.T) {
	got := connectors()
	assert.Contains(t, got, "ssh-relay")
	assert.Contains(t, got, "ssh-hostcert")
	assert.IsIncreasing(t, got)
	assert.Contains(t, newPipeEnv(t, 1).p.heartbeat().GetConnectors(), RelayCapability)
}

// One tunnel carries the connections of many users. The limits of a connection are those of
// one user's relayed stream: past its channels nobody else is refused, and its end takes no
// other with it.
func TestRelayChannelLimitPerUser(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRelayEnv(t, newPipeEnv(t, 10))
		full, other := r.relay(t, relayIP), r.relay(t, "203.0.113.8")
		c, o := r.login(t, full, "alice+fake"), r.login(t, other, "alice+fake")
		for range windowMaxChannelsPerConn {
			_, reqs, err := c.OpenChannel("session", nil)
			require.NoError(t, err)
			go gossh.DiscardRequests(reqs)
		}
		_, _, err := c.OpenChannel("session", nil)
		require.ErrorContains(t, err, "too many channels")
		_, code := run(t, o, false, "uptime")
		assert.Zero(t, code)

		require.NoError(t, c.Close())
		assert.Equal(t, "closed", full.closedWith(t))
		_, code = run(t, o, false, "uptime")
		assert.Zero(t, code)
		assert.False(t, other.isClosed())
	})
}
