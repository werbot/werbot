package httpproxy

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An upgrade is one request, however many frames follow; one that is refused
// takes nothing.
func TestBudgetUpgrade(t *testing.T) {
	u, l := newUpstream(t, echoWS), SharedLimiter(uuid.New(), Budget{PerHour: 1})
	off, _ := wsFront(t, proxyTo(t, u, Config{Budget: l}))
	on, _ := wsFront(t, proxyTo(t, u, Config{Budget: l, AllowWebSocket: true}))
	_, status, err := dialWS(t.Context(), wsURL(off), nil)
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, status)
	_, status, err = dialWS(t.Context(), wsURL(on), http.Header{"Origin": {"https://other.example.test"}})
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, status)

	c, status, err := dialWS(t.Context(), wsURL(on), nil)
	require.NoError(t, err, "the refused ones left the budget")
	require.Equal(t, http.StatusSwitchingProtocols, status)
	for range 3 {
		require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte("hi")))
		_, _, err = c.Read(t.Context())
		require.NoError(t, err)
	}
	_, status, err = dialWS(t.Context(), wsURL(on), nil)
	require.Error(t, err)
	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.Equal(t, 1, u.calls())
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
}

// roundTrip answers for the application without a connection.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The budget of an open session comes back with time: a request passes when
// the announced wait is over, not before. The clock is that of synctest.
func TestBudgetRefillsInSession(t *testing.T) {
	u := newUpstream(t, nil) // never called: the transport is a fake
	synctest.Test(t, func(t *testing.T) {
		p := proxyTo(t, u, Config{Budget: SharedLimiter(uuid.New(), Budget{PerMinute: 2})})
		p.rp.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
		})
		for range 2 {
			require.Equal(t, http.StatusOK, do(p, get("/")).Code)
		}
		for range 3 {
			w := do(p, get("/"))
			require.Equal(t, http.StatusTooManyRequests, w.Code)
			after, err := strconv.Atoi(w.Header().Get("Retry-After"))
			require.NoError(t, err)
			require.Equal(t, 30, after)
			time.Sleep(time.Duration(after)*time.Second - time.Millisecond)
			require.Equal(t, http.StatusTooManyRequests, do(p, get("/")).Code)
			time.Sleep(time.Millisecond)
			require.Equal(t, http.StatusOK, do(p, get("/")).Code)
		}
	})
}
