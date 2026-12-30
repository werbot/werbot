package httpsfront

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

// ahead is a front without a listener in a synctest bubble, so a test sees
// what its checks do without a request waiting for them. Its session is the
// one of the cookie "app-token-1".
type ahead struct {
	ctl      *fakeControl
	sessions *fakeSessions
	clock    *clock
	front    *Front
	drain    context.CancelFunc // ends Serve's context
	stop     context.CancelFunc // ends its stop context
}

func newAhead(t *testing.T) *ahead {
	t.Helper()
	a := &ahead{ctl: &fakeControl{}, sessions: &fakeSessions{}, clock: &clock{now: time.Now()}}
	a.front = New(a.ctl, a.sessions, nil, slog.New(slog.DiscardHandler))
	a.front.now = a.clock.Now
	a.front.base, a.drain = context.WithCancel(t.Context())
	a.front.stop, a.stop = context.WithCancel(t.Context())
	return a
}

// request serves a GET of path and returns its status once it is over.
func (a *ahead) request(ctx context.Context, path string) int {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	r.Header.Set("Cookie", appCookie("app-token-1"))
	w := httptest.NewRecorder()
	a.front.serveApp(w, r, grafana)
	return w.Code
}

// status is the status of a GET that must not wait for anything.
func (a *ahead) status(t *testing.T) int {
	t.Helper()
	res := a.start(t.Context(), "/")
	synctest.Wait()
	select {
	case code := <-res:
		return code
	default:
		t.Fatal("the request waits")
		return 0
	}
}

// start serves a GET of path in the background.
func (a *ahead) start(ctx context.Context, path string) <-chan int {
	res := make(chan int, 1)
	go func() { res <- a.request(ctx, path) }()
	return res
}

// waits fails when the request of res is over.
func waits(t *testing.T, res <-chan int, msg string) {
	t.Helper()
	synctest.Wait()
	select {
	case code := <-res:
		t.Fatalf("status %d without waiting: %s", code, msg)
	default:
	}
}

// hold makes every check from now on wait until the returned gate closes.
func (a *ahead) hold() chan struct{} {
	gate := make(chan struct{})
	a.ctl.set(func(c *fakeControl) { c.checkGate = gate })
	return gate
}

func (a *ahead) answer(err error) { a.ctl.set(func(c *fakeControl) { c.checkErr = err }) }

func (a *ahead) checks() int { all, _, _ := a.ctl.counts(); return all }

// checking is the number of checks in progress.
func (a *ahead) checking() int { synctest.Wait(); _, now, _ := a.ctl.counts(); return now }
