package httpsfront

import (
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFailedLoginsLimited: once a client used up FailBurst refused login
// codes and access tokens (Werbot-Token), its next code or access token
// gets 429 without a server round trip; a live session of it still works,
// and one more attempt is allowed every FailEvery.
func TestFailedLoginsLimited(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-live"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: a live session")

	state := e.login(t)
	for i := range FailBurst / 2 {
		resp, _ := e.get(t, appURL+"/.werbot/callback?code=bad", "Cookie", state)
		require.Equal(t, http.StatusForbidden, resp.StatusCode, "refused code %d", i)
		resp, _ = e.get(t, appURL+"/", TokenHeader, "bad-access-"+strconv.Itoa(i))
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "refused access token %d", i)
	}
	redeems := len(e.ctl.redeemed())
	require.Equal(t, FailBurst, redeems)

	resp, body := e.get(t, appURL+"/.werbot/callback?code=bad", "Cookie", state)
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Equal(t, "werbot: too many failed attempts, try again later\n", body)
	assert.Equal(t, "2", resp.Header.Get("Retry-After"))
	resp, _ = e.get(t, appURL+"/", TokenHeader, "bad-access-next")
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Equal(t, redeems, len(e.ctl.redeemed()), "no redeem reaches the server")

	resp, _ = e.get(t, appURL+"/", "Cookie", appCookie("app-token-live"))
	assert.Equal(t, http.StatusOK, resp.StatusCode, "a live session is not limited")

	e.clock.add(FailEvery)
	resp, _ = e.get(t, appURL+"/.werbot/callback?code=bad", "Cookie", state)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "one more attempt after FailEvery")
	assert.Equal(t, redeems+1, len(e.ctl.redeemed()))
}

// TestStaleCookiesDoNotBlockLogin: cookies whose app session ended, unknown
// cookies and policy denials of a live session are normal and never count:
// after many of them from one address a valid login code still redeems.
func TestStaleCookiesDoNotBlockLogin(t *testing.T) {
	e := newEnv(t, nil)
	for i := range 2 * FailBurst {
		resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("ended-"+strconv.Itoa(i)))
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "ended cookie %d", i)
		resp, _ = e.get(t, appURL+"/", "Cookie", appCookie("forged-"+strconv.Itoa(i)))
		require.Equal(t, http.StatusForbidden, resp.StatusCode, "denied cookie %d", i)
	}
	state := e.login(t)
	e.issue("good", state)
	resp, _ := e.get(t, appURL+"/.werbot/callback?code=good", "Cookie", state)
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode, "the valid login code redeems")
}

// TestLoginsAndOutageNotCharged: logins that succeed and attempts the
// server could not answer leave the budget untouched.
func TestLoginsAndOutageNotCharged(t *testing.T) {
	e := newEnv(t, nil)
	state := e.login(t)
	for i := range 2 * FailBurst {
		code := "good-" + strconv.Itoa(i)
		e.issue(code, state)
		resp, _ := e.get(t, appURL+"/.werbot/callback?code="+code, "Cookie", state)
		require.Equal(t, http.StatusSeeOther, resp.StatusCode, "login %d", i)
	}
	e.ctl.set(func(c *fakeControl) { c.redeemErr = ErrNotReady })
	for i := range 2 * FailBurst {
		resp, _ := e.get(t, appURL+"/.werbot/callback?code=any", "Cookie", state)
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "outage %d", i)
	}
}

// TestAccessTokensGiveBack: an access token (Werbot-Token) the server
// redeems, and one it could not answer, give their reserved attempt back:
// many of either from one address never get 429, and the budget is still
// whole for a refused token afterwards.
func TestAccessTokensGiveBack(t *testing.T) {
	e := newEnv(t, nil)
	for i := range 2 * FailBurst {
		resp, _ := e.get(t, appURL+"/", TokenHeader, "app-token-ci-"+strconv.Itoa(i))
		require.Equal(t, http.StatusOK, resp.StatusCode, "redeemed access token %d", i)
	}
	e.ctl.set(func(c *fakeControl) { c.redeemErr = ErrNotReady })
	for i := range 2 * FailBurst {
		resp, _ := e.get(t, appURL+"/", TokenHeader, "app-token-down-"+strconv.Itoa(i))
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "outage %d", i)
	}
	e.ctl.set(func(c *fakeControl) { c.redeemErr = nil })
	resp, _ := e.get(t, appURL+"/", TokenHeader, "bad-access")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "a refused token is still answered by the server")
}

// TestConcurrentAttemptsReserved: attempts in flight hold their share of
// the budget, so parallel attempts within one server round trip cannot go
// past it.
func TestConcurrentAttemptsReserved(t *testing.T) {
	e := newEnv(t, nil)
	state := e.login(t)
	gate := make(chan struct{})
	e.ctl.set(func(c *fakeControl) { c.redeemGate = gate })
	var limited atomic.Int32
	var wg sync.WaitGroup
	for range 2 * FailBurst {
		wg.Go(func() {
			resp, _ := e.get(t, appURL+"/.werbot/callback?code=bad", "Cookie", state)
			if resp.StatusCode == http.StatusTooManyRequests {
				limited.Add(1)
			}
		})
	}
	require.Eventually(t, func() bool { return limited.Load() == FailBurst }, 5*time.Second, time.Millisecond,
		"the attempts past the budget are refused while the others are in flight")
	close(gate)
	wg.Wait()
	assert.Equal(t, int32(FailBurst), limited.Load())
	assert.Len(t, e.ctl.redeemed(), FailBurst, "only the budget reaches the server")
}

// TestFailuresPerAddress: the budget is per client address; an attempt that
// succeeds gives its reservation back; an address with a full budget and
// nothing in flight is forgotten.
func TestFailuresPerAddress(t *testing.T) {
	var f failures
	now := time.Now()
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")
	for range 2 * FailBurst {
		require.True(t, f.take(a, now))
		f.done(a, now, false)
	}
	for range FailBurst {
		require.True(t, f.take(a, now))
		f.done(a, now, true)
	}
	assert.False(t, f.take(a, now), "a used up its budget")
	assert.True(t, f.take(b, now.Add(FailBurst*FailEvery)), "b has its own")
	f.mu.Lock()
	_, kept := f.byIP[a]
	f.mu.Unlock()
	assert.False(t, kept, "a, full again, is forgotten")
}
