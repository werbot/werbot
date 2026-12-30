package clientauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowAS answers a refresh only after release and, as the server does, takes
// each refresh token once.
type slowAS struct {
	srv     *httptest.Server
	asked   chan struct{} // one value per refresh request
	release chan struct{}
	fail    atomic.Bool // answer 500
	mu      sync.Mutex
	tokens  []string // refresh tokens received
}

func newSlowAS(t *testing.T) (*slowAS, string, *Profile) {
	t.Helper()
	as := &slowAS{asked: make(chan struct{}, 16), release: make(chan struct{}, 16)}
	as.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		as.mu.Lock()
		as.tokens = append(as.tokens, r.PostForm.Get("refresh_token"))
		next := strconv.Itoa(len(as.tokens) + 1)
		as.mu.Unlock()
		as.asked <- struct{}{}
		<-as.release
		if as.fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "access-" + next, "refresh_token": "refresh-" + next, "expires_in": 600})
	}))
	t.Cleanup(as.srv.Close)
	home := t.TempDir()
	p := &Profile{Server: as.srv.URL, Login: "alice", UserID: uuid.New(), OrgID: uuid.New(),
		AccessToken: "access-1", RefreshToken: "refresh-1", AccessExpiry: time.Now().Add(-time.Minute)}
	require.NoError(t, p.Save(home))
	return as, home, p
}

func (as *slowAS) received() []string {
	as.mu.Lock()
	defer as.mu.Unlock()
	return append([]string{}, as.tokens...)
}

// giveUp calls Token four times at once, each for 100 ms.
func giveUp(t *testing.T, p *Profile) {
	t.Helper()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			_, err := p.Token(ctx)
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
	wg.Wait()
}

// Callers that gave up leave no refresh of their own behind: when the shared
// one fails, nothing more is sent until somebody asks again.
func TestTokenFailedRefreshIsShared(t *testing.T) {
	as, _, p := newSlowAS(t)
	as.fail.Store(true)
	giveUp(t, p)
	<-as.asked
	close(as.release)
	select {
	case <-as.asked:
		t.Error("a caller that gave up sent its own refresh")
	case <-time.After(5 * lockStep): // a queued one takes the profile lock within one step
	}
	_, err := p.Token(t.Context()) // control: a new caller does ask
	require.Error(t, err)
	assert.Len(t, as.received(), 2)
}

// Callers that give up share one refresh, which still finishes and is saved:
// the next caller has its token, and no refresh token is sent twice.
func TestTokenRefreshOutlivesCallers(t *testing.T) {
	as, home, p := newSlowAS(t)
	giveUp(t, p)
	<-as.asked
	assert.Equal(t, []string{"refresh-1"}, as.received())

	as.release <- struct{}{}
	tok, err := p.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "access-2", tok)
	assert.Equal(t, []string{"refresh-1"}, as.received())
	saved, err := Current(home, env(nil))
	require.NoError(t, err)
	assert.Equal(t, "refresh-2", saved.RefreshToken)
	assert.WithinDuration(t, time.Now().Add(10*time.Minute), p.TokenExpiry(), time.Minute)

	expireSoon(t, home, p)
	as.release <- struct{}{}
	tok, err = p.Token(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "access-3", tok)
	assert.Equal(t, []string{"refresh-1", "refresh-2"}, as.received())
}

// While a refresh hangs, a canceled caller returns at once, whatever it asks
// the profile for.
func TestTokenCanceledCallerReturns(t *testing.T) {
	as, home, p := newSlowAS(t)
	first := make(chan error, 1)
	go func() { _, err := p.Token(context.Background()); first <- err }()
	<-as.asked
	for name, call := range map[string]func(context.Context) error{
		"token":  func(ctx context.Context) error { _, err := p.Token(ctx); return err },
		"signer": func(ctx context.Context) error { _, err := p.Signer(ctx, home); return err },
		"request": func(ctx context.Context) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, as.srv.URL, nil)
			require.NoError(t, err)
			res, err := p.HTTPClient().Do(req)
			if err == nil {
				_ = res.Body.Close()
			}
			return err
		},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(50*time.Millisecond, cancel)
		done := make(chan error, 1)
		go func() { done <- call(ctx) }()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.Canceled, name)
		case <-time.After(5 * time.Second):
			t.Errorf("%s still waits for the refresh", name)
		}
		cancel()
	}
	as.release <- struct{}{}
	for {
		select {
		case err := <-first:
			require.NoError(t, err)
			assert.Equal(t, []string{"refresh-1"}, as.received())
			return
		default:
			_ = p.TokenExpiry() // a reader neither waits nor races (werbot status --all)
		}
	}
}

// A caller whose context has already ended starts no refresh.
func TestTokenEndedCallerSendsNothing(t *testing.T) {
	as, home, p := newSlowAS(t)
	close(as.release)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := p.Token(ctx)
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-as.asked:
		t.Error("a refresh request was sent")
	case <-time.After(5 * lockStep):
	}
	_, err = p.Token(t.Context()) // control: a live caller does ask
	require.NoError(t, err)
	assert.Equal(t, []string{"refresh-1"}, as.received())

	_, err = p.Token(ctx) // a live token needs no request
	require.NoError(t, err)
	assert.NoFileExists(t, filepath.Join(Dir(home, p.Server), ".lock"))
}
