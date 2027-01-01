package gateway

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// lateChunks writes chunks of s to the spool of p at the given times after now.
func lateChunks(t *testing.T, p *Pipeline, s *Session, at ...time.Duration) {
	start := time.Now()
	for seq, d := range at {
		time.Sleep(time.Until(start.Add(d)))
		assert.NoError(t, p.spool.Append(s.ID, seq, make([]byte, 32), []byte("gz")))
	}
}

// After the cancel a drain waits for the disk while something gets there every 10 s, and
// 20 s at most.
func TestDrainWaitsWhileWriting(t *testing.T) {
	const sec = time.Second
	for name, tc := range map[string]struct {
		chunks []time.Duration // of the first session, after the cancel
		ends   []time.Duration // of the sessions, after the cancel
		broken bool            // the disk takes nothing: only the sessions go
		want   time.Duration
		stop   time.Duration // with the delivery of the ends, which does not get through
		cause  string
		states int // of recordings, left out
	}{
		"long write":           {chunks: []time.Duration{4 * sec, 11 * sec, 18 * sec}, ends: []time.Duration{19 * sec}, want: 19 * sec, stop: 20 * sec},
		"ends only":            {ends: []time.Duration{6 * sec, 12 * sec, 18 * sec}, want: 18 * sec, stop: 20 * sec},
		"quick":                {ends: []time.Duration{sec}, want: sec, stop: 11 * sec},
		"broken disk":          {ends: []time.Duration{6 * sec, 12 * sec, 18 * sec}, broken: true, want: 18 * sec, stop: 18 * sec},
		"no progress":          {ends: []time.Duration{time.Minute}, want: 10 * sec, stop: 10 * sec, cause: "no progress"},
		"no progress any more": {chunks: []time.Duration{2 * sec, 5 * sec}, ends: []time.Duration{time.Minute}, want: 15 * sec, stop: 15 * sec, cause: "no progress", states: 1},
		"too long":             {chunks: []time.Duration{9 * sec, 18 * sec}, ends: []time.Duration{21 * sec}, want: 20 * sec, stop: 20 * sec, cause: "time limit reached", states: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newPipeEnv(t, 10)
				e.f.with(func(f *fakeControl) { f.upErr = errDown }) // all stays in the spool
				if tc.broken {
					require.NoError(t, e.p.spool.Shutdown())
				}
				for i, end := range tc.ends {
					s := e.open(t, "blocker", KindExec)
					go func() {
						_ = e.p.Run(t.Context(), s, funcConn{typ: "blocker", kinds: []Kind{KindExec}, serve: func(ctx context.Context, s *Session) error {
							<-ctx.Done()
							start := time.Now()
							if i == 0 {
								lateChunks(t, e.p, s, tc.chunks...)
							}
							time.Sleep(time.Until(start.Add(end)))
							return ctx.Err()
						}})
					}()
				}
				synctest.Wait()

				start := time.Now()
				limit := e.p.drain(sec)
				assert.Equal(t, sec+tc.want, time.Since(start))
				e.p.waitEnds(limit)
				assert.Equal(t, sec+tc.stop, time.Since(start), "the delivery has 10 s, but not more than the rest of the 20 s")
				if tc.cause == "" {
					assert.NotContains(t, e.log.String(), "did not end after cancel")
				} else {
					assert.Contains(t, e.log.String(), `cause="`+tc.cause+`"`)
				}
				if tc.states == 0 {
					assert.NotContains(t, e.log.String(), "no time left")
				} else {
					assert.Contains(t, e.log.String(), fmt.Sprintf(`"drain: no time left to write the state of recordings" sessions=%d`, tc.states))
				}
				assert.Equal(t, tc.states, e.p.spool.SaveStates(time.Now()), "the states that are behind")
				time.Sleep(time.Minute) // the sessions that the drain left
			})
		})
	}
}

// A client that takes no more data has a second after a long write, inside the 20 s.
func TestDrainBoundsStalledClientAfterWrite(t *testing.T) {
	for ends, want := range map[time.Duration]time.Duration{
		12 * time.Second:         13 * time.Second,
		19500 * time.Millisecond: 20 * time.Second,
	} {
		t.Run(ends.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var e *pipeEnv
				e = newSSHServeEnv(t, func(ctx context.Context, s *Session) error {
					<-ctx.Done()
					lateChunks(t, e.p, s, ends/2, ends)
					return ctx.Err()
				})
				r := newRelayEnv(t, e)
				st := r.relay(t, relayIP)
				s, err := r.login(t, st, "alice+srv").NewSession()
				require.NoError(t, err)
				require.NoError(t, s.RequestPty("xterm", 40, 120, gossh.TerminalModes{}))
				require.NoError(t, s.Start("uname"))
				synctest.Wait()
				require.Len(t, r.p.active.ids(), 1)
				st.slow.Store(int64(time.Hour))
				assert.Equal(t, want, drains(r.p, 0))
				assert.Contains(t, r.log.String(), "drain: a client did not take the end of its session in time")
			})
		})
	}
}
