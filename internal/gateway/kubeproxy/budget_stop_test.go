package kubeproxy_test

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/spdystream"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/websocket"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// stops are the budgets at which a stream stops: at the limit of its command, or because
// the gateway has nothing left for it over what each may hold.
var stops = map[string]int64{"its limit": 1 << 40, "a full gateway": 0}

// A stream that stopped ends as fast as one that runs, whatever ends it and whichever side
// does not read.
func TestHeldStoppedEnds(t *testing.T) {
	const grace, soon = 50 * time.Millisecond, time.Second
	for name, end := range map[string]func(e *execEnv, c *rawClient){
		"terminated":     func(e *execEnv, _ *rawClient) { e.kids.opened()[0].cut(reason("terminated")) },
		"access lost":    func(e *execEnv, _ *rawClient) { e.kids.opened()[0].cut(reason("access_revoked")) },
		"policy too old": func(e *execEnv, _ *rawClient) { e.kids.opened()[0].cut(reason("policy_stale")) },
		"session":        func(e *execEnv, _ *rawClient) { e.end(reason("terminated")) },
		"client leaves":  func(_ *execEnv, c *rawClient) { _ = c.conn.Close() },
	} {
		for from, run := range map[string]func(ctx context.Context, c *kubetest.Command) error{
			"cluster": func(_ context.Context, c *kubetest.Command) error { return fill(c.Stdout) },
			"client":  func(ctx context.Context, _ *kubetest.Command) error { <-ctx.Done(); return nil },
		} {
			for at, limit := range stops {
				t.Run(name+"/"+from+"/"+at, func(t *testing.T) {
					eachClient(t, func(t *testing.T, connect func(*testing.T, *half) *rawClient) {
						used := kubeproxy.SetHeld(t, limit)
						kubeproxy.SetEndGrace(t, grace)
						kubeproxy.SetStreamTimes(t, 0, 20*time.Millisecond, 0)
						var passed atomic.Int64
						e := newExecEnv(t, (*execEnv).overHTTP, func(ctx context.Context, c *kubetest.Command) error {
							c.Stdout = io.MultiWriter(c.Stdout, countTo(&passed))
							return run(ctx, c)
						})
						e.kids.forget = true
						c := connect(t, e.half())
						if from == "cluster" {
							c.conn.mu.Lock()
							defer c.conn.mu.Unlock()
						} else {
							go fill(io.MultiWriter(writerFunc(c.write), countTo(&passed))) //nolint:errcheck // ends with the connection
						}
						require.Positive(t, still(t, passed.Load), "positive control: it ran")
						require.Empty(t, e.sink.kept(), "and goes on")
						end(e, c)
						e.half().requireEnded(t, grace+soon)
						requireGivenBack(t, used)
					})
				})
			}
		}
	}
}

// Nor does a stream that stopped live for ever because both sides are there: neither the
// pings of the cluster, which has more to write, nor those of the client are activity.
func TestHeldStoppedIsIdle(t *testing.T) {
	const idle, beat = 500 * time.Millisecond, 20 * time.Millisecond
	for at, limit := range stops {
		for protocol, pings := range map[string]func(t *testing.T, h *half) (c *rawClient, ping func() error){
			"SPDY":      pingSPDY,
			"WebSocket": pingWebSocket,
		} {
			t.Run(at+"/"+protocol, func(t *testing.T) {
				used := kubeproxy.SetHeld(t, limit)
				kubeproxy.SetEndGrace(t, 50*time.Millisecond)
				kubeproxy.SetStreamTimes(t, 0, beat, 0)
				var wrote, pinged atomic.Int64
				e := newExecEnv(t, (*execEnv).overHTTP, func(_ context.Context, c *kubetest.Command) error {
					return fill(io.MultiWriter(c.Stdout, countTo(&wrote)))
				})
				e.kids.forget, e.kids.idle = true, idle
				c, ping := pings(t, e.half())
				c.conn.mu.Lock()
				defer c.conn.mu.Unlock()
				go func() {
					for ping() == nil {
						pinged.Add(1)
						time.Sleep(beat)
					}
				}()
				e.half().requireEnded(t, idle+3*time.Second)
				require.Greater(t, pinged.Load(), int64(idle/beat/2), "positive control: the client is there")
				require.Greater(t, wrote.Load(), int64(kubeproxy.FreeHeld/2), "positive control: the output stopped, it was not silent")
				require.Equal(t, "werbot: session closed: idle timeout", e.lines(t, 1)[0].Error)
				requireGivenBack(t, used)
			})
		}
	}
}

func pingSPDY(t *testing.T, h *half) (*rawClient, func() error) {
	g := h.dial(t)
	c := upgradeSPDY(t, g)
	streams := map[string]*spdystream.Stream{}
	for _, name := range []string{"error", "stdin", "stdout"} {
		streams[name] = openStream(t, c, name)
	}
	id := byte(1)
	return &rawClient{conn: g, out: streams["stdout"]}, func() error {
		_, err := g.Write(frame(spdyControl|6, 4, 0, 0, 0, id)) // c would wait for the answer
		id += 2
		return err
	}
}

func pingWebSocket(t *testing.T, h *half) (*rawClient, func() error) {
	c := rawWebSocket(t, h)
	return c, func() error {
		_, err := c.conn.Write([]byte{0x80 | websocket.PingFrame, 0x80, 0, 0, 0, 0}) // masked with 0
		return err
	}
}
