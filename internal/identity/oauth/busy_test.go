package oauth_test

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// held is a transaction that has run a locking statement until free.
func held(t *testing.T, pool *pgxpool.Pool, query string, args ...any) (free func()) {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	free = sync.OnceFunc(func() { _ = tx.Rollback(context.Background()) }) // a timer can call it beside the end of the test
	t.Cleanup(free)
	_, err = tx.Exec(t.Context(), query, args...)
	require.NoError(t, err)
	return free
}

// accountFree reports whether nobody has the account of the member.
func (s passwordStand) accountFree(t *testing.T) bool {
	t.Helper()
	err := pgx.BeginFunc(t.Context(), s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR UPDATE NOWAIT", s.fx.MemberID)
		return err
	})
	if err != nil {
		require.True(t, apperr.IsBusy(err), err)
	}
	return err == nil
}

// busyGrants is what a token request of each flow says when others hold it up.
var busyGrants = map[string]string{"code exchange": "temporarily_unavailable", "MCP code exchange": "temporarily_unavailable", "device code exchange": "slow_down"}

// TestGrantStandsBehindRemoval: every way to a CLI session waits behind whoever takes the
// right of an instance admin from the person, without their account, and gets through after.
func TestGrantStandsBehindRemoval(t *testing.T) {
	for name, g := range cliGrants {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newPasswordStand(t)
			grant := g.prepare(t, s)
			free := held(t, s.pool, "SELECT pg_advisory_xact_lock(1465079120, hashtext($1::uuid::text))", s.fx.MemberID)
			done := make(chan error, 1)
			go func() { done <- grant() }()
			login := dbtest.LoginPool(t, s.pool)
			require.Eventually(t, func() bool {
				var n int
				require.NoError(t, login.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event = 'advisory'`).Scan(&n))
				return n == 1
			}, 3*time.Second, 5*time.Millisecond, "the sign-in waits in the queue")
			assert.True(t, s.accountFree(t))
			free()
			require.NoError(t, <-done)
		})
	}
}

// TestBusyGrantStaysUnspent: while an organization holds the membership, no way to a CLI
// session has the account for longer than half a second at a time. It ends as busy, the
// device flow in the word that makes the client go on polling, and the code, the approval or
// the request of the person is good for another try.
func TestBusyGrantStaysUnspent(t *testing.T) {
	for name, g := range cliGrants {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newPasswordStand(t)
			b := dbtest.NewTenant(t, s.pool, "b")
			rows := dbtest.Rows(t, s.pool, b.ID)
			grant := g.prepare(t, s)
			free := held(t, s.pool, "SELECT FROM membership WHERE user_id = $1 FOR UPDATE", s.fx.MemberID)
			begin, done := time.Now(), make(chan error, 1)
			go func() { done <- grant() }()
			var longest time.Duration
			var err error
			for taken, over := time.Now(), false; !over; time.Sleep(5 * time.Millisecond) {
				select {
				case err = <-done:
					over = true
				default:
				}
				if s.accountFree(t) {
					taken = time.Now()
				}
				longest = max(longest, time.Since(taken))
				require.Less(t, time.Since(begin), 6*time.Second, "the sign-in still waits")
			}
			assert.Greater(t, longest, 300*time.Millisecond, "control: it had the account")
			assert.Less(t, longest, time.Second)
			if want := busyGrants[name]; want != "" {
				require.EqualError(t, err, want)
			} else {
				require.ErrorIs(t, err, apperr.ErrUnavailable)
				require.ErrorContains(t, err, "busy, try again later")
			}
			free()
			require.NoError(t, grant(), "the same try later")
			assert.Equal(t, rows, dbtest.Rows(t, s.pool, b.ID))
		})
	}
}

// TestRevokeBusy: others hold the CLI session that its client ends. For 1.2 s: the request
// ends it. During all tries: 503 with Retry-After, the session is live, and the same request
// ends it later.
func TestRevokeBusy(t *testing.T) {
	s := newStand(t)
	tr := newSession(t, s)
	const row = "SELECT FROM cli_session FOR UPDATE"
	ask := func() (status int, retry string) {
		res, err := http.PostForm(s.srv.URL+"/oauth/revoke", url.Values{"client_id": {oauth.ClientCLI}, "token": {tr.RefreshToken}})
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		return res.StatusCode, res.Header.Get("Retry-After")
	}
	free := held(t, s.pool, row)
	status, retry := ask()
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, "5", retry)
	reason, _ := session(t, s)
	assert.Empty(t, reason, "the session is live")
	free()

	free = held(t, s.pool, row)
	time.AfterFunc(1200*time.Millisecond, free)
	begin := time.Now()
	status, retry = ask()
	assert.Equal(t, http.StatusOK, status)
	assert.Empty(t, retry)
	assert.Greater(t, time.Since(begin), time.Second, "control: it has waited")
	reason, _ = session(t, s)
	assert.Equal(t, "logout", reason)
}
