package httpsfront

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCheckAhead: from half of CheckTTL on a request starts the check and
// does not wait for it; from CheckTTL on it waits. All of them share one
// check.
func TestCheckAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAhead(t)
		gate := a.hold()
		require.Equal(t, http.StatusOK, a.status(t))
		a.clock.add(CheckTTL/2 - 1)
		require.Equal(t, http.StatusOK, a.status(t))
		assert.Zero(t, a.checks(), "no check in the first half of CheckTTL")

		a.clock.add(1)
		require.Equal(t, http.StatusOK, a.status(t), "the request does not wait for the check it starts")
		assert.Equal(t, 1, a.checking())
		a.clock.add(CheckTTL/2 - 1)
		require.Equal(t, http.StatusOK, a.status(t), "nor does the last one before CheckTTL")

		a.clock.add(1)
		res := a.start(t.Context(), "/")
		waits(t, res, "at CheckTTL a request waits for the check")
		assert.Equal(t, 1, a.checks(), "one check so far")
		close(gate)
		assert.Equal(t, http.StatusOK, <-res)
	})
}

// TestCheckIdle: only requests start checks.
func TestCheckIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAhead(t)
		a.front.now = time.Now // the clock of the bubble, which timers follow too
		require.Equal(t, http.StatusOK, a.status(t))
		<-time.After(time.Hour)
		synctest.Wait()
		assert.Zero(t, a.checks())
		require.Equal(t, http.StatusOK, a.status(t))
		assert.Equal(t, 1, a.checks(), "positive control: the next request checks")
	})
}

// TestCheckCountsFromStart: a check and an open vouch for the session from
// their start, not from their answer.
func TestCheckCountsFromStart(t *testing.T) {
	t.Run("open", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newAhead(t)
			a.sessions.gate = make(chan struct{})
			res := a.start(t.Context(), "/")
			waits(t, res, "the session is opening")
			a.clock.add(CheckTTL)
			checked := a.hold()
			close(a.sessions.gate)
			waits(t, res, "the open started CheckTTL ago")
			close(checked)
			assert.Equal(t, http.StatusOK, <-res)
		})
	})
	t.Run("check", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := newAhead(t)
			require.Equal(t, http.StatusOK, a.status(t))
			first := a.hold()
			a.clock.add(CheckTTL / 2)
			require.Equal(t, http.StatusOK, a.status(t))
			require.Equal(t, 1, a.checking())
			a.clock.add(CheckTTL)
			res := a.start(t.Context(), "/")
			waits(t, res, "the check runs")

			second := a.hold()
			close(first)
			waits(t, res, "the check it waited for started CheckTTL ago")
			assert.Equal(t, 2, a.checks())
			close(second)
			assert.Equal(t, http.StatusOK, <-res)
		})
	})
}

// TestCheckOutlivesRequest: the client of the request that started a check
// goes away; the check goes on and its answer counts.
func TestCheckOutlivesRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAhead(t)
		require.Equal(t, http.StatusOK, a.status(t))
		gate := a.hold()
		a.clock.add(CheckTTL / 2)
		ctx, cancel := context.WithCancel(t.Context())
		require.Equal(t, http.StatusOK, a.request(ctx, "/"))
		cancel()
		require.Equal(t, 1, a.checking(), "the check goes on")

		close(gate)
		require.Zero(t, a.checking())
		a.clock.add(CheckTTL/2 - 1)
		require.Equal(t, http.StatusOK, a.status(t))
		assert.Equal(t, 1, a.checks(), "the session is fresh from the start of that check")
	})
}

// TestCheckAheadRefused: a refusal found by a check no request waits for
// ends the session and its open streams at once, and every later request
// gets the refusal, also while the session is still closing.
func TestCheckAheadRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"app session ended", ErrAppSessionEnded, http.StatusUnauthorized},
		{"denied", ErrDenied, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := newAhead(t)
				a.sessions.linger = make(chan struct{})
				closed := sync.OnceFunc(func() { close(a.sessions.linger) })
				defer closed()
				stream := a.start(t.Context(), "/stream")
				waits(t, stream, "positive control: the stream is open")
				gate := a.hold()
				a.clock.add(CheckTTL / 2)
				require.Equal(t, http.StatusOK, a.status(t))
				waits(t, stream, "the check has no answer yet")

				a.answer(tc.err)
				close(gate)
				synctest.Wait()
				_, ends, calls := a.sessions.snapshot()
				require.Equal(t, []error{tc.err}, ends, "the session ends without another request")
				waits(t, stream, "the session is closing")
				assert.Equal(t, tc.status, a.status(t))
				closed()
				<-stream
				_, _, after := a.sessions.snapshot()
				assert.Equal(t, calls, after, "no request reaches the app after the refusal")
				assert.Equal(t, 1, a.checks())
			})
		})
	}
}

// TestCheckRefusedBeforeEnd: from the refusal on no request reaches the app,
// also before the end of the session has begun.
func TestCheckRefusedBeforeEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAhead(t)
		a.sessions.ending = make(chan struct{})
		end := sync.OnceFunc(func() { close(a.sessions.ending) })
		defer end()
		require.Equal(t, http.StatusOK, a.status(t))
		a.answer(ErrDenied)
		a.clock.add(CheckTTL / 2)
		require.Equal(t, http.StatusOK, a.status(t), "the request that starts the check")
		_, ends, calls := a.sessions.snapshot()
		require.Empty(t, ends)

		res := a.start(t.Context(), "/")
		waits(t, res, "the refused session has not ended yet")
		end()
		assert.Equal(t, http.StatusForbidden, <-res)
		_, ends, after := a.sessions.snapshot()
		assert.Equal(t, []error{ErrDenied}, ends)
		assert.Equal(t, calls, after, "no request reaches the app after the refusal")
	})
}

// TestCheckAheadOutage: a check ahead of time that does not reach the
// server changes nothing until CheckTTL, and the next one starts at least a
// second later; then requests get 503 until the server is back, and
// each may try at once.
func TestCheckAheadOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAhead(t)
		require.Equal(t, http.StatusOK, a.status(t))
		a.answer(ErrNotReady)
		a.clock.add(CheckTTL / 2)
		require.Equal(t, http.StatusOK, a.status(t))
		require.Equal(t, http.StatusOK, a.status(t))
		a.clock.add(time.Second - 1)
		require.Equal(t, http.StatusOK, a.status(t))
		assert.Equal(t, 1, a.checks(), "no second attempt within a second")
		a.clock.add(1)
		require.Equal(t, http.StatusOK, a.status(t))
		assert.Equal(t, 2, a.checks(), "the next attempt")
		a.clock.add(14*time.Second - 1)
		require.Equal(t, http.StatusOK, a.status(t))
		assert.Equal(t, 3, a.checks())
		a.clock.add(1)
		for range 2 {
			assert.Equal(t, http.StatusServiceUnavailable, a.status(t))
		}
		assert.Equal(t, 5, a.checks(), "no pause from CheckTTL on")

		a.answer(nil)
		assert.Equal(t, http.StatusOK, a.status(t))
		opens, ends, _ := a.sessions.snapshot()
		assert.Len(t, opens, 1, "the session outlived the outage")
		assert.Empty(t, ends)
	})
}

// TestCheckOneAtATime: many requests at once, at every age of the session,
// never make two checks at one time.
func TestCheckOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAhead(t)
		for range 40 {
			var wg sync.WaitGroup
			for range 16 {
				wg.Go(func() {
					assert.Equal(t, http.StatusOK, a.request(t.Context(), "/"))
				})
			}
			a.clock.add(CheckTTL / 5) // while they run
			wg.Wait()
		}
		synctest.Wait()
		all, now, most := a.ctl.counts()
		assert.Greater(t, all, 5, "positive control: the session was checked")
		assert.Zero(t, now)
		assert.Equal(t, 1, most)
	})
}

// TestCheckEndsWithGateway: the drain does not cut a check, a request that
// waits for it gets its answer; the end of the gateway does, which is no
// refusal of the session.
func TestCheckEndsWithGateway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAhead(t)
		require.Equal(t, http.StatusOK, a.status(t))
		gate := a.hold()
		a.clock.add(CheckTTL)
		res := a.start(t.Context(), "/")
		waits(t, res, "positive control: the check runs")
		a.drain()
		require.Equal(t, 1, a.checking(), "the check goes on through the drain")
		close(gate)
		require.Equal(t, http.StatusOK, <-res)

		a.hold()
		a.clock.add(CheckTTL / 2)
		require.Equal(t, http.StatusOK, a.status(t))
		require.Equal(t, 1, a.checking())
		a.stop()
		assert.Zero(t, a.checking(), "no check outlives the gateway")
		_, ends, _ := a.sessions.snapshot()
		assert.Empty(t, ends)
	})
}

// TestServeStopsChecks: a check nothing waits for does not hold up Serve,
// and it ends with Serve's stop context.
func TestServeStopsChecks(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	e.ctl.set(func(c *fakeControl) { c.checkGate = make(chan struct{}) }) // never closes
	e.clock.add(CheckTTL / 2)
	resp, _ = e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	checking := func() int { _, now, _ := e.ctl.counts(); return now }
	require.Eventually(t, func() bool { return checking() == 1 }, 5*time.Second, time.Millisecond)

	e.stop()
	select {
	case err := <-e.done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the check holds up the shutdown")
	}
	e.done = closedErr()
	e.stopAll()
	require.Eventually(t, func() bool { return checking() == 0 }, 5*time.Second, time.Millisecond, "the check ends with the gateway")
}
