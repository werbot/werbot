package identity

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// releasingConnector is a fakeConnector whose released links are due again.
type releasingConnector struct{ *fakeConnector }

func (c releasingConnector) ReleaseLink(_ context.Context, idpID uuid.UUID, subject string) error {
	if l := (sdk.ExternalLink{Ref: c.link.Ref, UserID: c.link.UserID, Subject: subject}); idpID == l.Ref.IdPID {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.links = append(c.links, l)
	}
	return nil
}

// TestRecheckBusy: the provider says that bob is inactive while others hold his
// membership. During the first try only: he is disabled in the same run. During all of
// them: nothing has changed, his link is due in the next run, and that one disables him.
// The provider is asked once in a run.
func TestRecheckBusy(t *testing.T) {
	stand := func(t *testing.T) (*recheckStand, pgx.Tx) {
		s := newRecheckStand(t, answer(sdk.RecheckResult{Active: false}, nil))
		s.conn.link = s.conn.links[0]
		s.svc.cfg.Connectors = NewConnectors()
		require.NoError(t, s.svc.cfg.Connectors.Add(releasingConnector{s.conn}))
		s.svc.pool = shortWaits(t, s.svc.pool)
		tx, err := s.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		require.NoError(t, lock("SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", s.org, s.bob)(tx))
		return s, tx
	}
	t.Run("once", func(t *testing.T) {
		s, held := stand(t)
		done := make(chan error, 1)
		go func() { done <- s.run() }()
		lockWaits(t, s.pool, true)
		lockWaits(t, s.pool, false)
		require.NoError(t, held.Rollback(t.Context()))
		require.NoError(t, <-done)
		assert.Equal(t, "idp", s.disabledReason())
		assert.Len(t, s.audits("member.deprovision", s.bob), 1)
		assert.Len(t, s.conn.asked, 1)
		assert.Empty(t, s.conn.links, "checked")
	})
	t.Run("all the time", func(t *testing.T) {
		s, held := stand(t)
		require.ErrorIs(t, s.run(), ErrNotSignedOut)
		assert.Empty(t, s.disabledReason())
		cookies, reason := s.sessions()
		assert.Equal(t, []any{1, ""}, []any{cookies, reason})
		assert.Empty(t, s.audits("member.deprovision", s.bob))
		assert.Len(t, s.conn.asked, 1)
		require.Len(t, s.conn.links, 1, "due in the next run")

		require.NoError(t, held.Rollback(t.Context()))
		require.NoError(t, s.run())
		assert.Equal(t, "idp", s.disabledReason())
		assert.Len(t, s.audits("member.deprovision", s.bob), 1)
	})
	t.Run("another error", func(t *testing.T) {
		s, held := stand(t)
		require.NoError(t, held.Rollback(t.Context()))
		failMembership(t, s.pool)
		err := s.run()
		require.ErrorContains(t, err, "broken")
		require.NotErrorIs(t, err, ErrNotSignedOut)
		assert.Len(t, s.conn.asked, 1)
		assert.Empty(t, s.conn.links, "not in every run")
	})
}

// failMembership makes every change of a membership fail with an error that another try
// does not mend.
func failMembership(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for _, sql := range []string{"CREATE FUNCTION broken() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'broken'; END $$",
		"CREATE TRIGGER broken BEFORE UPDATE ON membership FOR EACH ROW EXECUTE FUNCTION broken()"} {
		_, err := dbtest.OwnerPool(t, pool).Exec(t.Context(), sql)
		require.NoError(t, err)
	}
}

// shortWaits is pool whose database gives up a wait for a lock after 300 ms.
func shortWaits(t *testing.T, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "300ms"
	short, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(short.Close)
	return short
}

// lockWaits returns once some transaction waits for a lock (yes), or none does.
func lockWaits(t *testing.T, pool *pgxpool.Pool, yes bool) {
	t.Helper()
	login := dbtest.LoginPool(t, pool)
	require.Eventually(t, func() bool {
		return yes == (count(t, login, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`) > 0)
	}, 10*time.Second, 5*time.Millisecond)
}
