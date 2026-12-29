package app

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/tunnel"
)

// testOrgKeys returns the organization keys of a replica on pool.
func testOrgKeys(t *testing.T, pool *pgxpool.Pool) *orgkey.Keys {
	t.Helper()
	box, err := secretbox.New(make([]byte, 32), nil)
	require.NoError(t, err)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	return keys
}

// TestOrgStateForgetsKeys: a notification makes the replica forget the
// destroyed key of that organization and of no other; a payload that is no
// organization is logged; a notification that was lost with the connection is
// made up for by the reconnect, as is one about GeoIP, the license or the AS keys.
func TestOrgStateForgetsKeys(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys, login := dbtest.SystemPool(t, pool), dbtest.LoginPool(t, pool)
	keys, logs := testOrgKeys(t, pool), &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	var listens, reloads atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	reload := func(context.Context) error { reloads.Add(1); return nil }
	done := listenNotify(ctx, pool, tunnel.NewHub(), limits.NewPlans(logger), reload, func() { listens.Add(1) }, reload, keys, &subscriptions{}, logger)
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool { return listens.Load() == 1 }, 5*time.Second, 5*time.Millisecond)

	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	open := map[uuid.UUID]func() error{}
	for _, org := range []uuid.UUID{a, b} {
		ct, keyID, err := keys.Seal(t.Context(), org, []byte("pw"))
		require.NoError(t, err)
		open[org] = func() error { _, err := keys.Open(t.Context(), org, ct, keyID); return err }
	}
	_, err := sys.Exec(t.Context(), "DELETE FROM org_key")
	require.NoError(t, err)
	require.NoError(t, open[a](), "cached until it is forgotten")

	for _, payload := range []string{"*", "", uuid.Nil.String(), a.String()} {
		_, err = sys.Exec(t.Context(), "SELECT pg_notify($1, $2)", pgnotify.OrgStateChanged, payload)
		require.NoError(t, err)
	}
	forgotten := func(org uuid.UUID) {
		t.Helper()
		require.EventuallyWithT(t, func(c *assert.CollectT) { assert.ErrorIs(c, open[org](), orgkey.ErrNoKey) }, 10*time.Second, 10*time.Millisecond)
	}
	forgotten(a)
	require.NoError(t, open[b](), "the key of B stays")
	assert.Contains(t, logs.String(), "ignoring org_state_changed payload")

	_, err = login.Exec(t.Context(), "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND query LIKE 'LISTEN%'")
	require.NoError(t, err)
	forgotten(b) // when the connection drops

	ct, keyID, err := keys.Seal(t.Context(), b, []byte("pw")) // the next attempt is a second away
	require.NoError(t, err)
	open[b] = func() error { _, err := keys.Open(t.Context(), b, ct, keyID); return err }
	_, err = sys.Exec(t.Context(), "DELETE FROM org_key")
	require.NoError(t, err)
	require.NoError(t, open[b]())
	require.EqualValues(t, 1, listens.Load(), "the connection is still down")
	forgotten(b) // at the reconnect
	require.Eventually(t, func() bool { return listens.Load() == 2 }, 5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool { return reloads.Load() == 4 }, 5*time.Second, 5*time.Millisecond, "GeoIP and the AS keys, at each LISTEN")
}
