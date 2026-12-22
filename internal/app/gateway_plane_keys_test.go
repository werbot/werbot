package app

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// TestOrgStateForgetsKeys: a notification makes the replica forget the
// destroyed key of that organization and of no other; a payload that is no
// organization is logged; a notification that was lost with the connection is
// made up for by the reconnect.
func TestOrgStateForgetsKeys(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys, login := dbtest.SystemPool(t, pool), dbtest.LoginPool(t, pool)
	box, err := secretbox.New(make([]byte, 32), nil)
	require.NoError(t, err)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	logs := &syncBuffer{}
	var listens atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- pgnotify.Listen(ctx, pool, map[string]func(string){
			pgnotify.OrgStateChanged: orgStateChanged(keys, slog.New(slog.NewTextHandler(logs, nil))),
		}, func() { keys.ForgetAll(); listens.Add(1) }, func() {})
	}()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool { return listens.Load() == 1 }, 5*time.Second, 5*time.Millisecond)

	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	open := map[uuid.UUID]func() error{}
	for _, org := range []uuid.UUID{a, b} {
		ct, keyID, err := keys.Seal(t.Context(), org, []byte("pw"))
		require.NoError(t, err)
		open[org] = func() error { _, err := keys.Open(t.Context(), org, ct, keyID); return err }
	}
	_, err = sys.Exec(t.Context(), "DELETE FROM org_key")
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
	forgotten(b)
	require.Eventually(t, func() bool { return listens.Load() == 2 }, 5*time.Second, 5*time.Millisecond)
}
