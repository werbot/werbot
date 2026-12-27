package gateway

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// heldPrograms open web terminals that take none of the input that follows.
var heldPrograms = map[string]func(t *testing.T) (*webLink, *serverStream){
	"silent program": func(t *testing.T) (*webLink, *serverStream) {
		l := linkWeb(t, newWebEnv(t, 10))
		return l, l.openLinked(terminalTicket("blocker"))
	},
	"waits for an approval": func(t *testing.T) (*webLink, *serverStream) {
		w := newWebEnv(t, 10)
		w.f.onStart = func(ctx context.Context) { <-ctx.Done() }
		l := linkWeb(t, w)
		return l, l.openLinked(terminalTicket("echo"))
	},
	"waits for a moderator": func(t *testing.T) (*webLink, *serverStream) {
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(steps(doWait(waitLine)))})
		l := linkWeb(t, serveWeb(t, e))
		return l, l.openLinked(terminalTicket("echo"))
	},
	"paused": func(t *testing.T) (*webLink, *serverStream) {
		ch := steps(doStart)
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(ch)})
		l := linkWeb(t, serveWeb(t, e))
		st := l.openLinked(terminalTicket("echo"))
		synctest.Wait()
		ch <- doPause("r")
		return l, st
	},
}

// seconds is how long a session may outlive its stream.
const seconds = 6 * time.Second

// reasons are the end reasons of all sessions that l ran.
func (l *webLink) reasons() (all []string) {
	l.f.with(func(f *fakeControl) {
		for _, e := range f.ends {
			all = append(all, e.reason)
		}
	})
	return all
}

// The end of the stream ends the session within seconds and for the same
// reason, whether or not input waits for the session: a browser that left as
// closed, a server that stops as closed, a lost connection as error.
func TestStreamEndEndsHeldSession(t *testing.T) {
	const pingLimit = 25 * time.Second // the tunnel notices a dead server
	for name, end := range map[string]struct {
		how    func(*testing.T, *webLink, *serverStream)
		within time.Duration
		reason string
	}{
		"browser left":    {func(_ *testing.T, _ *webLink, st *serverStream) { st.close("closed") }, 0, "closed"},
		"server stops":    {func(_ *testing.T, _ *webLink, st *serverStream) { st.close("error") }, 0, "closed"},
		"connection lost": {func(_ *testing.T, l *webLink, _ *serverStream) { l.lose() }, 0, "error"},
		"server dead":     {func(t *testing.T, l *webLink, _ *serverStream) { t.Cleanup(l.stop()) }, pingLimit, "error"},
	} {
		for program, open := range heldPrograms {
			for typed, keys := range map[string][]string{"no input": nil, "input waits": {"a", "b", "c"}} {
				t.Run(name+"/"+program+"/"+typed, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						l, st := open(t)
						synctest.Wait()
						st.types(keys...)
						synctest.Wait()
						require.Equal(t, 1, l.p.active.used(), "the session runs")

						end.how(t, l, st)
						time.Sleep(end.within + seconds)
						synctest.Wait()
						assert.Equal(t, []string{end.reason}, l.reasons())
						assert.Zero(t, l.p.active.used(), "its place is free")
						l.f.with(func(f *fakeControl) {
							assert.Equal(t, len(f.recs), len(slices.DeleteFunc(slices.Clone(f.events), func(e string) bool { return e != "close" })),
								"every recording ends, after the end of its session")
						})
						assert.NotContains(t, l.log.String(), "level=ERROR")
					})
				})
			}
		}
	}
}

// A session whose browser is there goes on for as long as its limits allow,
// with input that waits and without; only the first asks the server anything.
func TestHeldSessionStays(t *testing.T) {
	for program, open := range heldPrograms {
		t.Run(program, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, st := open(t)
				synctest.Wait()
				time.Sleep(time.Hour)
				assert.Zero(t, st.asks.Load(), "a terminal without waiting input costs nothing")
				st.types("a", "b", "c")
				time.Sleep(time.Hour)
				synctest.Wait()
				assert.EqualValues(t, time.Hour/leftCheck, st.asks.Load())
				assert.Empty(t, l.reasons())
				assert.Equal(t, 1, l.p.active.used())
			})
		})
	}
}

// A viewer or a moderator that leaves ends only the own stream.
func TestViewerLeavesHeldSession(t *testing.T) {
	for name, ticket := range map[string]func(uuid.UUID) WebTicket{"observer": observeTicket, "moderator": moderateTicket} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, owner := heldPrograms["paused"](t)
				synctest.Wait()
				owner.types("a", "b", "c")
				l.ctl.mu.Lock()
				l.ctl.user = bob
				l.ctl.mu.Unlock()
				viewer := l.openLinked(ticket(l.session(t)))
				synctest.Wait()
				viewer.close("closed")
				time.Sleep(time.Hour)
				synctest.Wait()
				assert.Empty(t, l.reasons())
				assert.Equal(t, 1, l.p.active.used())

				owner.close("closed")
				time.Sleep(seconds)
				assert.Equal(t, []string{"closed"}, l.reasons(), "positive control")
			})
		})
	}
}

// A connection that stands still for less than the ping limit ends nothing:
// the input goes on where it stopped.
func TestHeldSessionOutlivesShortLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ch := steps(doStart)
		e, _ := newGateEnv(t, &testGate{on: "echo", admit: scripted(ch)})
		rec := &capturedSink{sum: sha256.New()}
		e.p.cfg.Recording = func(uuid.UUID, int, int, string) RecordingSink { return rec }
		l := linkWeb(t, serveWeb(t, e))
		st := l.openLinked(terminalTicket("echo"))
		synctest.Wait()
		ch <- doPause("r")
		synctest.Wait()
		st.types("a", "b", "c")
		resume := l.stop()
		time.Sleep(20 * time.Second)
		resume()
		time.Sleep(time.Minute)
		assert.Empty(t, l.reasons())
		ch <- doResume
		synctest.Wait()
		assert.Subset(t, rec.events, []string{"o:a", "o:b", "o:c"})
		st.close("closed")
		time.Sleep(time.Second)
		assert.Equal(t, []string{"closed"}, l.reasons())
	})
}

// takenErr is a stream whose reports fail with err.
type takenErr struct {
	*fakeStream
	err error
}

func (s takenErr) Taken(int) error { return s.err }

// Only a stream that is over ends the input, also when an earlier report found
// that out; any other failure of a report does not.
func TestReportFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		ends bool
	}{
		"over":        {fmt.Errorf("send: %w", io.EOF), true},
		"other error": {errors.New("temporary"), false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				st := &fakeStream{ctx: ctx, in: make(chan frame, 3), closed: make(chan struct{})}
				st.in <- frame{data: []byte("a")}
				st.in <- frame{data: []byte("b")}
				st.in <- browserClosed
				term := newWebTerminal(takenErr{st, tc.err})
				defer term.Close()
				ended := false
				go term.pump(func(error) { ended = true })
				go term.report()
				_, err := term.Read(make([]byte, 1)) // and nothing more
				require.NoError(t, err)
				time.Sleep(time.Hour)
				synctest.Wait()
				assert.Equal(t, tc.ends, ended)
			})
		})
	}
}

// What the browser sent before it left reaches a program that takes it slowly.
func TestLeftInputReachesSlowProgram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &fakeStream{ctx: t.Context(), in: make(chan frame, 9), closed: make(chan struct{})}
		for range 8 {
			st.in <- frame{data: []byte("x")}
		}
		st.in <- browserClosed
		term := newWebTerminal(takenErr{st, io.EOF})
		go term.pump(func(error) {})
		go term.report()
		got := 0
		for b := make([]byte, 1); ; got++ {
			time.Sleep(leftCheck * 3 / 4)
			if _, err := term.Read(b); err != nil {
				require.ErrorIs(t, err, io.EOF)
				break
			}
		}
		assert.Equal(t, 8, got)
	})
}

// Input has leftCheck from the moment it begins to wait, however long the
// terminal was idle before.
func TestLeftInputWaitsFromItsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &fakeStream{ctx: t.Context(), in: make(chan frame, 2), closed: make(chan struct{})}
		term := newWebTerminal(takenErr{st, io.EOF})
		go term.pump(func(error) {})
		go term.report()
		time.Sleep(leftCheck * 9 / 10)
		st.in <- frame{data: []byte("x")}
		st.in <- browserClosed
		time.Sleep(leftCheck * 9 / 10)
		n, err := term.Read(make([]byte, 1))
		require.NoError(t, err)
		assert.Equal(t, 1, n)
	})
}
