package clientauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const getSessionPath = "/werbot.v1.AuthService/GetSession"

// sessionStub forwards everything to as, and once armed answers GetSession itself.
type sessionStub struct {
	srv     *httptest.Server
	armed   atomic.Bool
	reached chan struct{} // closed on the first armed GetSession
}

func newSessionStub(t *testing.T, as *fakeAS, answer func(http.ResponseWriter, *http.Request)) *sessionStub {
	t.Helper()
	target, err := url.Parse(as.srv.URL)
	require.NoError(t, err)
	fwd := httputil.NewSingleHostReverseProxy(target)
	s := &sessionStub{reached: make(chan struct{})}
	var once atomic.Bool
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != getSessionPath || !s.armed.Load() {
			fwd.ServeHTTP(w, r)
			return
		}
		if once.CompareAndSwap(false, true) {
			close(s.reached)
		}
		answer(w, r)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// A login that fails after the token was issued ends the new session and leaves the old profile alone.
func TestLoginFailureAfterTokenRevokesNewSession(t *testing.T) {
	tests := []struct {
		name   string
		answer func(http.ResponseWriter, *http.Request)
		cancel bool
		check  func(*testing.T, error)
	}{
		{"canceled while the session is read", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, true,
			func(t *testing.T, err error) { require.ErrorIs(t, err, context.Canceled) }},
		{"the session read fails", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }, false,
			func(t *testing.T, err error) { require.ErrorContains(t, err, "read the session") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			as := newFakeAS(t)
			stub := newSessionStub(t, as, tc.answer)
			home := t.TempDir()
			_, err := Login(context.Background(), home, stub.srv.URL, LoginOptions{OpenBrowser: browse(t)}) // positive control: the unarmed stub lets a login through
			require.NoError(t, err)
			old, err := load(home, stub.srv.URL)
			require.NoError(t, err)
			as.mu.Lock()
			as.revokes = nil
			as.mu.Unlock()
			stub.armed.Store(true)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := Login(ctx, home, stub.srv.URL, LoginOptions{OpenBrowser: browse(t)})
				done <- err
			}()
			if tc.cancel {
				select {
				case <-stub.reached:
				case <-time.After(5 * time.Second):
					t.Fatal("GetSession did not arrive")
				}
				cancel()
			}
			tc.check(t, <-done)

			as.mu.Lock()
			defer as.mu.Unlock()
			assert.Equal(t, []string{as.refresh}, as.revokes, "exactly the new token is revoked")
			assert.NotEqual(t, old.RefreshToken, as.refresh)
			saved, err := load(home, stub.srv.URL)
			require.NoError(t, err)
			assert.Equal(t, old.RefreshToken, saved.RefreshToken, "the old profile is untouched")
		})
	}
}
