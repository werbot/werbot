package gateway

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// heldClose is a recording whose Close waits: the end of its session is not written yet.
type heldClose struct {
	RecordingSink
	closing chan<- struct{}
	release <-chan struct{}
}

func (r heldClose) Close(ctx context.Context) error {
	r.closing <- struct{}{}
	<-r.release
	return r.RecordingSink.Close(ctx)
}

// Sessions of a connection that is gone wait until their end is written. They keep none of the
// input that nobody read, whichever ends first: the budget does not know them any more.
func TestGoneConnectionKeepsNoInput(t *testing.T) {
	const sessions, input = 4, 4 * windowChannelWindowSize
	for name, sessionFirst := range map[string]bool{"the connection ends first": false, "the session ends first": true} {
		t.Run(name, func(t *testing.T) {
			b := newTestBudget(1 << 40)
			closing, release, over := make(chan struct{}, sessions), make(chan struct{}), make(chan struct{})
			withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec}, serve: func(ctx context.Context, s *Session) error {
				s.Recording = heldClose{s.Recording, closing, release}
				select {
				case <-over:
				case <-ctx.Done():
				}
				return nil
			}})
			cfg := Config{MaxSessions: sessions}
			e := newSSHEnv(t, cfg)
			e.m["rflood"] = uuid.New()
			e.f.setPolicy(compileTest(t, e.m, sshPolicies, nil, res{"rflood", "flood", "flood"}))
			e = e.serveBudget(t, cfg, time.Minute, b)
			heap := sshWindowHeap()
			c := e.client(t, "alice+flood")
			for range sessions {
				_, err := startInput(t, c, "wait").Write(make([]byte, windowChannelWindowSize))
				require.NoError(t, err)
			}
			cw := theConn(t, b)
			require.Eventually(t, func() bool { return cw.wireIn.Load() > input }, 10*time.Second, time.Millisecond)
			ended := func() {
				for range sessions {
					select {
					case <-closing:
					case <-time.After(10 * time.Second):
						t.Fatal("a session goes on")
					}
				}
			}
			if sessionFirst {
				close(over)
				ended()
			}
			require.Greater(t, sshWindowHeap()-heap, int64(input), "positive control: the input is held")
			require.NoError(t, c.Close())
			if !sessionFirst {
				ended()
			}
			assert.Eventually(t, func() bool { return sshWindowHeap()-heap < input/4 }, 10*time.Second, 20*time.Millisecond, "the input is still held")
			assert.Equal(t, sessions, e.p.active.used(), "positive control: the ends still wait")
			close(release)
		})
	}
}

// restChannel is a channel that x/crypto ended, with rest in its buffer.
type restChannel struct {
	gossh.Channel
	rest *strings.Reader
}

func (c restChannel) Read(p []byte) (int, error) { return c.rest.Read(p) }

// The rest of the input goes only when both are true: the connector has returned and the
// channel is ended. Before that the connector gets it, after that nobody does, and a reader
// that is left sees no end of the input.
func TestInputIsDroppedAfterBoth(t *testing.T) {
	for name, channelFirst := range map[string]bool{"channel first": true, "session first": false} {
		t.Run(name, func(t *testing.T) {
			in := restChannel{rest: strings.NewReader(strings.Repeat("x", 100<<10))}
			ch := newWindowChannel(quietChannel{in}, &connWindow{}, nil, uuid.Nil)
			cl := newSSHClient()
			cl.ch = cl.channel(ch)
			ch.client.Store(cl)
			steps := []func(){func() { ch.over(false) }, func() { dropInput(context.WithValue(t.Context(), sshClientKey{}, cl)) }}
			if !channelFirst {
				steps[0], steps[1] = steps[1], steps[0]
			}
			steps[0]()
			n, err := ch.Read(make([]byte, 10))
			require.NoError(t, err)
			require.Equal(t, 10, n, "the connector still reads")
			ch.reading.Lock() // a read that still waits: the end of the session does not wait for it
			steps[1]()
			ch.reading.Unlock()
			require.Eventually(t, func() bool {
				ch.reading.Lock()
				defer ch.reading.Unlock()
				return in.rest.Len() == 0
			}, 5*time.Second, time.Millisecond)
			n, err = ch.Read(make([]byte, 10))
			require.Zero(t, n)
			require.Error(t, err)
			require.NotErrorIs(t, err, io.EOF)
		})
	}
}
