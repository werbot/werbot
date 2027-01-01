package recorder_test

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
)

const (
	waitLimit = 64 << 10 // of a session: 64 chunks
	waitChunk = 1 << 10
)

// timedServer is a strictServer whose chunks go through chunk first, which takes the time
// of a call or fails it.
type timedServer struct {
	*strictServer
	chunk   func(id uuid.UUID) error
	reports atomic.Int32
}

func (u *timedServer) ModuleCall(context.Context, string, []byte) ([]byte, error) {
	u.reports.Add(1)
	return nil, nil
}

func (u *timedServer) UploadChunk(ctx context.Context, id uuid.UUID, seq int, hash, gz []byte) error {
	if err := cmp.Or(u.chunk(id), ctx.Err()); err != nil {
		return err
	}
	return u.strictServer.UploadChunk(ctx, id, seq, hash, gz)
}

// got is the number of chunks of session id on the server.
func (u *timedServer) got(id uuid.UUID) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.chunks[id])
}

// waitSpool is a running spool in a synctest bubble, on a disk that costs no time.
type waitSpool struct {
	*recorder.Spool
	up   *timedServer
	stop func() // of Run
}

func newWaitSpool(t *testing.T, limit int64, chunk func(id uuid.UUID) error) *waitSpool {
	t.Helper()
	up := &timedServer{strictServer: newStrictServer(), chunk: chunk}
	sp, err := recorder.OpenSpool(t.TempDir(), up, recorder.SpoolOptions{Limit: waitLimit, Max: limit}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	sp.SetSync(func(*os.File) error { return nil })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = sp.Run(ctx) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return &waitSpool{Spool: sp, up: up, stop: stop}
}

// write is a session of n chunks that writes as fast as the spool lets it. It returns the
// longest wait and the error that ended it.
func (w *waitSpool) write(id uuid.UUID, n int, done <-chan struct{}) (longest time.Duration, err error) {
	for seq := range n {
		if err := w.Append(id, seq, make([]byte, 32), make([]byte, waitChunk)); err != nil {
			return longest, err
		}
		start := time.Now()
		w.Wait(id, done)
		longest = max(longest, time.Since(start))
	}
	return longest, nil
}

func takes(d time.Duration) func(uuid.UUID) error {
	return func(uuid.UUID) error { time.Sleep(d); return nil }
}

var errAway = connect.NewError(connect.CodeUnavailable, errors.New("down"))

var errStore = connect.NewError(connect.CodeResourceExhausted, errors.New("the bucket does not answer"))

// Sessions that write faster than the server takes it slow down and come to their end, each
// within its limit, and a session with little output is served beside them.
func TestSpoolWaitForUpload(t *testing.T) {
	const chunks = 1000
	for _, sessions := range []int{1, 5} {
		synctest.Test(t, func(t *testing.T) {
			w := newWaitSpool(t, 0, takes(10*time.Millisecond))
			var wg sync.WaitGroup
			for i := range sessions {
				wg.Go(func() {
					_, err := w.write(numbered(i), chunks, nil)
					assert.NoError(t, err)
				})
			}
			time.Sleep(3 * time.Second) // all wait by now
			for i := range sessions {
				require.Greater(t, w.Pending(numbered(i)), int64(waitLimit*9/10))
			}
			little := numbered(sessions)
			_, err := w.write(little, 2, nil)
			require.NoError(t, err)
			time.Sleep(time.Second)
			require.Equal(t, 2, w.up.got(little))
			wg.Wait()
			time.Sleep(time.Minute)
			for i := range sessions {
				require.Equal(t, chunks, w.up.got(numbered(i)))
			}
		})
	}
}

// A server that is away or cannot store for less than 15 s ends no session, also the second
// time: it is tried every second. After that a session goes on to its limit without another wait, until the
// server answers again, and the tries become rare.
func TestSpoolWaitServerAway(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		back    []float64 // seconds after the start
	}{
		{"away short", errAway, []float64{18, 34}},
		{"away long", errAway, []float64{3600}},
		{"store short", errStore, []float64{18, 34}},
		{"store long", errStore, []float64{3600}},
	} {
		short := len(tc.back) > 1
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, last := time.Now(), time.Now()
				var early, late time.Duration // longest pauses between two calls
				w := newWaitSpool(t, 0, func(uuid.UUID) error {
					if time.Since(start) < 20*time.Second || short {
						early = max(early, time.Since(last))
					} else {
						late = max(late, time.Since(last))
					}
					last = time.Now()
					time.Sleep(10 * time.Millisecond)
					for i, from := range []float64{5, 21}[:len(tc.back)] {
						if d := time.Since(start).Seconds(); d > from && d < tc.back[i] {
							return tc.failure
						}
					}
					return nil
				})
				longest, err := w.write(numbered(1), 1500, nil)
				wrote := time.Since(start)
				time.Sleep(time.Minute)
				w.stop()
				require.Less(t, early, 1300*time.Millisecond)
				if short {
					require.NoError(t, err)
					require.Less(t, longest, 15*time.Second)
					return
				}
				require.ErrorIs(t, err, recorder.ErrSpoolFull)
				require.InDelta(t, 20, wrote.Seconds(), 0.1, "one wait, not one for each chunk")
				require.Greater(t, late, 3*time.Second)
			})
		})
	}
}

// While the recording store is down the server still takes the ends of other sessions. They
// do not make a session wait longer.
func TestSpoolWaitStoreDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		w := newWaitSpool(t, 0, func(uuid.UUID) error {
			time.Sleep(10 * time.Millisecond)
			if time.Since(start) > 5*time.Second {
				return errAway
			}
			return nil
		})
		var wg sync.WaitGroup
		wg.Go(func() {
			for range 20 {
				time.Sleep(3 * time.Second)
				assert.NoError(t, w.End(uuid.New(), "closed", nil, nil))
			}
		})
		_, err := w.write(numbered(1), 1500, nil)
		wrote := time.Since(start)
		wg.Wait()
		require.ErrorIs(t, err, recorder.ErrSpoolFull)
		require.InDelta(t, 20, wrote.Seconds(), 0.2)
	})
}

// A call without an answer ends at its deadline after 10 s. When the next one gets through, no
// session is cut.
func TestSpoolWaitNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, hung := time.Now(), false
		w := newWaitSpool(t, 0, func(uuid.UUID) error {
			time.Sleep(10 * time.Millisecond)
			if !hung && time.Since(start) > 5*time.Second {
				hung = true
				time.Sleep(10 * time.Second)
				return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
			}
			return nil
		})
		longest, err := w.write(numbered(1), 1500, nil)
		require.NoError(t, err)
		require.Greater(t, longest, 10*time.Second)
	})
}

// The upload of a session fails once, beside sessions that have failed for long and pause. It
// is tried again soon, is not cut and goes on at its pace.
func TestSpoolWaitFailsOnce(t *testing.T) {
	const bad = 5
	for name, failure := range map[string]error{"store": errStore, "no server": errAway} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				good, failed, start := numbered(bad), false, time.Now()
				w := newWaitSpool(t, 0, func(id uuid.UUID) error {
					if id != good {
						time.Sleep(5 * time.Second)
						return errStore
					}
					time.Sleep(10 * time.Millisecond)
					if !failed && time.Since(start) > 5*time.Minute+time.Second {
						failed = true
						return failure
					}
					return nil
				})
				for i := range bad {
					_, err := w.write(numbered(i), 1, nil)
					require.NoError(t, err)
				}
				time.Sleep(5 * time.Minute)
				longest, err := w.write(good, 10000, nil)
				require.NoError(t, err)
				require.True(t, failed)
				require.Less(t, longest, 10*time.Second)
			})
		})
	}
}

// A call that found no server long ago does not count against a session that begins now.
func TestSpoolWaitOldMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		w := newWaitSpool(t, 0, func(uuid.UUID) error {
			switch calls++; calls {
			case 1:
				return errAway
			case 2:
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("no"))
			}
			time.Sleep(3 * time.Second)
			return nil
		})
		_, err := w.write(numbered(1), 1, nil)
		require.NoError(t, err)
		time.Sleep(time.Hour)
		_, err = w.write(numbered(2), 100, nil)
		require.NoError(t, err)
	})
}

// The chunks of one session never find the server, those of others do. It holds up neither
// those before it nor those after it, and goes on to its limit 15 s after that is clear.
func TestSpoolWaitOneMisses(t *testing.T) {
	const chunks = 1500
	for bad := 1; bad <= 3; bad++ {
		synctest.Test(t, func(t *testing.T) {
			w := newWaitSpool(t, 0, func(id uuid.UUID) error {
				time.Sleep(10 * time.Millisecond)
				if id == numbered(bad) {
					return errAway
				}
				return nil
			})
			var wg sync.WaitGroup
			for i := 1; i <= 3; i++ {
				wg.Go(func() {
					start := time.Now()
					longest, err := w.write(numbered(i), chunks, nil)
					if i == bad {
						assert.ErrorIs(t, err, recorder.ErrSpoolFull)
						assert.Less(t, time.Since(start), 20*time.Second)
						return
					}
					assert.NoError(t, err)
					assert.Less(t, longest, 3*time.Second)
					assert.Less(t, time.Since(start), 40*time.Second, "at the pace of the server")
				})
			}
			wg.Wait()
		})
	}
}

// A session that waits gets its turn between the first failures of many others.
func TestSpoolWaitFirstFailures(t *testing.T) {
	const bad = 100
	synctest.Test(t, func(t *testing.T) {
		good := numbered(bad)
		w := newWaitSpool(t, 0, func(id uuid.UUID) error {
			if id != good {
				time.Sleep(5 * time.Second)
				return errStore
			}
			return nil
		})
		for i := range bad {
			_, err := w.write(numbered(i), 1, nil)
			require.NoError(t, err)
		}
		longest, err := w.write(good, 100, nil)
		require.NoError(t, err)
		require.Less(t, longest, 6*time.Second)
	})
}

// What ends a session or the spool ends the wait at once.
func TestSpoolWaitEnds(t *testing.T) {
	for name, end := range map[string]func(w *waitSpool, over chan struct{}){
		"session over": func(_ *waitSpool, over chan struct{}) { close(over) },
		"drain":        func(w *waitSpool, _ chan struct{}) { w.Drain() },
		"shutdown":     func(w *waitSpool, _ chan struct{}) { w.stop(); _ = w.Shutdown() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWaitSpool(t, 0, takes(3*time.Second))
				over := make(chan struct{})
				id := numbered(1)
				_, err := w.write(id, waitLimit/waitChunk-1, nil)
				require.NoError(t, err)
				require.NoError(t, w.Append(id, waitLimit/waitChunk-1, make([]byte, 32), make([]byte, waitChunk)))
				waited := make(chan time.Time, 1)
				go func() { w.Wait(id, over); waited <- time.Now() }()
				synctest.Wait()
				require.Empty(t, waited)
				end(w, over)
				start := time.Now()
				require.Zero(t, (<-waited).Sub(start))
			})
		})
	}
}

// A session that the server refuses does not wait any more.
func TestSpoolWaitRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		w := newWaitSpool(t, 0, func(uuid.UUID) error {
			time.Sleep(time.Second)
			if time.Since(start) > 5*time.Second {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("no"))
			}
			return nil
		})
		_, err := w.write(numbered(1), 1000, nil)
		require.Error(t, err)
		require.NotErrorIs(t, err, recorder.ErrSpoolFull)
		require.InDelta(t, 6, time.Since(start).Seconds(), 1.1)
	})
}

// The upload of some sessions fails for good, each time after some seconds. They go on to
// their limit 15 s after their first failure; the others are not cut and come to their end.
func TestSpoolWaitOthersFail(t *testing.T) {
	const bad, good = 5, 3
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		w := newWaitSpool(t, 0, func(id uuid.UUID) error {
			for i := range bad {
				if id == numbered(i) {
					time.Sleep(5 * time.Second)
					return errStore
				}
			}
			time.Sleep(10 * time.Millisecond)
			return nil
		})
		var wg sync.WaitGroup
		var longest [good]time.Duration
		for i := range bad + good {
			wg.Go(func() {
				l, err := w.write(numbered(i), 500, nil)
				if i >= bad {
					longest[i-bad] = l
					assert.NoError(t, err)
					return
				}
				assert.ErrorIs(t, err, recorder.ErrSpoolFull)
				assert.LessOrEqual(t, time.Since(start), (bad*5+16)*time.Second)
			})
		}
		wg.Wait()
		t.Logf("longest waits of the others: %v, all done after %v", longest, time.Since(start))
		time.Sleep(time.Minute)
		for i := range good {
			require.Equal(t, 500, w.up.got(numbered(bad+i)))
		}
	})
}

// Sessions whose upload fails after some seconds hold up the others for one such call at a
// time, and not while they pause.
func TestSpoolFailedApart(t *testing.T) {
	const bad = 10
	synctest.Test(t, func(t *testing.T) {
		good := numbered(bad)
		w := newWaitSpool(t, 0, func(id uuid.UUID) error {
			if id == good {
				return nil
			}
			time.Sleep(5 * time.Second)
			return errStore
		})
		for i := range bad {
			_, err := w.write(numbered(i), 1, nil)
			require.NoError(t, err)
		}
		time.Sleep(2 * time.Minute) // each failed once
		longest := time.Duration(0)
		for seq := range 200 {
			start := time.Now()
			require.NoError(t, w.Append(good, seq, make([]byte, 32), make([]byte, waitChunk)))
			for w.Pending(good) > 0 {
				time.Sleep(10 * time.Millisecond)
			}
			longest = max(longest, time.Since(start))
			time.Sleep(time.Second)
		}
		require.Less(t, longest, 6*time.Second)
	})
}

// Many sessions with a few chunks each make a round of the uploader long. Nobody is cut.
func TestSpoolWaitManySessions(t *testing.T) {
	const others = 500
	synctest.Test(t, func(t *testing.T) {
		w := newWaitSpool(t, 0, takes(5*time.Millisecond))
		var wg sync.WaitGroup
		for i := range others {
			wg.Go(func() {
				_, err := w.write(numbered(i), 20, nil)
				assert.NoError(t, err)
			})
		}
		longest, err := w.write(numbered(others), 100, nil)
		require.NoError(t, err)
		t.Logf("longest wait beside %d sessions: %v", others, longest)
		wg.Wait()
	})
}

// Sessions that wait leave room in the spool, as much as each of them holds: the gateway
// goes on to take new sessions.
func TestSpoolWaitLeavesRoom(t *testing.T) {
	const sessions, room = 16, 8 * waitLimit
	synctest.Test(t, func(t *testing.T) {
		w := newWaitSpool(t, room, takes(10*time.Millisecond))
		over := make(chan struct{})
		var wg sync.WaitGroup
		for i := range sessions {
			wg.Go(func() {
				_, err := w.write(numbered(i), 400, over)
				assert.NoError(t, err)
			})
		}
		time.Sleep(10 * time.Second) // the first ones may have taken all of it and give it back
		for range 300 {
			time.Sleep(100 * time.Millisecond)
			assert.LessOrEqual(t, w.Total(), int64(room*sessions/(sessions+1)+sessions*waitChunk))
		}
		wg.Wait()
	})
}

// The spool is full of what ended sessions left. An ordinary session does not notice it,
// and one with much output waits only for its own upload.
func TestSpoolWaitFullSpool(t *testing.T) {
	const left, room = 40, 40 * 25 * waitChunk // half of what they left
	for name, call := range map[string]func(uuid.UUID) error{
		"server answers": takes(5 * time.Millisecond),
		"server away":    func(uuid.UUID) error { return errAway },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				full := make(chan struct{})
				w := newWaitSpool(t, room, func(id uuid.UUID) error {
					<-full
					return call(id)
				})
				for i := range left {
					for seq := range 50 {
						require.NoError(t, w.Append(numbered(i), seq, make([]byte, 32), make([]byte, waitChunk)))
					}
					require.NoError(t, w.Close(numbered(i)))
				}
				close(full)
				time.Sleep(time.Second)
				if name == "server answers" {
					more, err := w.write(numbered(left+1), 20, nil)
					require.NoError(t, err)
					t.Logf("longest wait of a session with 20 chunks at once: %v", more)
					require.Less(t, more, time.Second)
				}
				id, longest := numbered(left), time.Duration(0)
				for seq := range 20 {
					require.NoError(t, w.Append(id, seq, make([]byte, 32), make([]byte, waitChunk/4)))
					start := time.Now()
					w.Wait(id, nil)
					longest = max(longest, time.Since(start))
					time.Sleep(time.Second)
				}
				require.Zero(t, longest)
			})
		})
	}
}

// A report does not wait for the end of a session that always has more to send.
func TestSpoolReportBesideWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWaitSpool(t, 0, takes(10*time.Millisecond))
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, err := w.write(numbered(1), 1000, nil)
			assert.NoError(t, err)
		}()
		time.Sleep(3 * time.Second)
		require.NoError(t, w.Report("test.revoked", []byte("r1")))
		time.Sleep(20 * time.Millisecond)
		require.EqualValues(t, 1, w.up.reports.Load())
		select {
		case <-done:
			t.Fatal("the session is over: nothing was held")
		default:
		}
		<-done
	})
}
