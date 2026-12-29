package oidclogin

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestRecheckBusy: the provider refuses the refresh token of bob while others hold his
// membership. During the first try only: his sessions end in the same run. During all of
// them: nothing has changed, his link is due in the next run, and that one ends them. The
// token goes to the provider once in a run.
func TestRecheckBusy(t *testing.T) {
	busy := func(t *testing.T) (*stand, uuid.UUID, *atomic.Int32, pgx.Tx) {
		s := newStand(t)
		bob := s.linked(2 * time.Hour)
		s.op.Disable("sub-bob")
		cfg := s.app.Config()
		cfg.ConnConfig.RuntimeParams["lock_timeout"] = "300ms"
		short, err := pgxpool.NewWithConfig(t.Context(), cfg)
		require.NoError(t, err)
		t.Cleanup(short.Close)
		s.svc = identity.New(short, &dbtest.Mails{}, identity.Config{WebURL: s.srv.URL, Box: s.box, Keys: s.keys})
		asked, op := new(atomic.Int32), s.op.Client().Transport
		s.cfg.HTTPClient = &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/token") {
				asked.Add(1)
			}
			return op.RoundTrip(r)
		})}
		tx, err := s.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", s.org, bob)
		require.NoError(t, err)
		return s, bob, asked, tx
	}
	run := func(s *stand) error { return Recheck(context.Background(), s.store, s.svc, s.cfg) }
	t.Run("once", func(t *testing.T) {
		s, bob, asked, held := busy(t)
		login := dbtest.LoginPool(t, s.app)
		waits := func(yes bool) {
			require.Eventually(t, func() bool {
				var n int
				require.NoError(t, login.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
				return yes == (n > 0)
			}, 10*time.Second, 5*time.Millisecond)
		}
		done := make(chan error, 1)
		go func() { done <- run(s) }()
		waits(true)
		waits(false)
		require.NoError(t, held.Rollback(t.Context()))
		require.NoError(t, <-done)
		cookies, reason := s.sessions(bob)
		assert.Equal(t, []any{0, "idp"}, []any{cookies, reason})
		assert.EqualValues(t, 1, asked.Load())
	})
	t.Run("all the time", func(t *testing.T) {
		s, bob, asked, held := busy(t)
		refresh, _ := s.linkState()
		require.ErrorIs(t, run(s), identity.ErrNotSignedOut)
		cookies, reason := s.sessions(bob)
		assert.Equal(t, []any{1, ""}, []any{cookies, reason})
		assert.EqualValues(t, 1, asked.Load())
		after, _ := s.linkState()
		assert.Equal(t, refresh, after, "the refused token stays for the next run")

		require.NoError(t, held.Rollback(t.Context()))
		require.NoError(t, run(s), "the next run, not the one after RecheckAfter")
		cookies, reason = s.sessions(bob)
		assert.Equal(t, []any{0, "idp"}, []any{cookies, reason})
		after, _ = s.linkState()
		assert.Empty(t, after)
	})
	t.Run("a renewal", func(t *testing.T) {
		s, bob, asked, held := busy(t)
		require.ErrorIs(t, RecheckUser(t.Context(), s.store, s.svc, s.cfg, s.org, bob), ErrIdPRejected)
		cookies, _ := s.sessions(bob)
		assert.Equal(t, 1, cookies, "not applied")
		assert.EqualValues(t, 1, asked.Load())

		require.NoError(t, held.Rollback(t.Context()))
		require.ErrorIs(t, RecheckUser(t.Context(), s.store, s.svc, s.cfg, s.org, bob), ErrIdPRejected, "asked again at once")
		cookies, _ = s.sessions(bob)
		assert.Zero(t, cookies)
	})
	t.Run("another error", func(t *testing.T) {
		s, _, asked, held := busy(t)
		require.NoError(t, held.Rollback(t.Context()))
		for _, sql := range []string{"CREATE FUNCTION broken() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'broken'; END $$",
			"CREATE TRIGGER broken BEFORE UPDATE ON membership FOR EACH ROW EXECUTE FUNCTION broken()"} {
			_, err := dbtest.OwnerPool(t, s.pool).Exec(t.Context(), sql)
			require.NoError(t, err)
		}
		err := run(s)
		require.ErrorContains(t, err, "broken")
		require.NotErrorIs(t, err, identity.ErrNotSignedOut)
		require.NoError(t, run(s), "not due in the next run")
		assert.EqualValues(t, 1, asked.Load())
	})
}
