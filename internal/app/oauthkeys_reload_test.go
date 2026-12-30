package app

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/tunnel"
)

// TestOAuthKeysReloadNonBlocking: werbot_oauth_key_changed only kicks the
// keys reloader. The first LISTEN reloads the keys (onReconnect); while that
// reload hangs, the LISTEN goroutine keeps delivering (a license change
// arrives), and the key notifications during it give exactly one more reload.
func TestOAuthKeysReloadNonBlocking(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx, cancel := context.WithCancel(t.Context())
	var calls, licenses atomic.Int32
	release := make(chan struct{})
	keysReload := func(ctx context.Context) error {
		calls.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	}
	done := listenNotify(ctx, pool, tunnel.NewHub(), limits.NewPlans(slog.New(slog.DiscardHandler)), func(context.Context) error { return nil }, func() { licenses.Add(1) },
		keysReload, testOrgKeys(t, pool), &subscriptions{}, slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool { return calls.Load() == 1 && licenses.Load() == 1 }, 5*time.Second, 5*time.Millisecond,
		"the first LISTEN reloads the keys and the license")

	notify := func(channel string) {
		t.Helper()
		_, err := sys.Exec(context.WithoutCancel(ctx), "SELECT pg_notify($1, '')", channel)
		require.NoError(t, err)
	}
	notify(pgnotify.OAuthKeyChanged)
	notify(pgnotify.OAuthKeyChanged)
	notify(pgnotify.LicenseChanged)
	require.Eventually(t, func() bool { return licenses.Load() == 2 }, 5*time.Second, 5*time.Millisecond,
		"a hung keys reload does not block the LISTEN goroutine")
	assert.Equal(t, int32(1), calls.Load(), "no second reload while one runs")

	close(release)
	require.Eventually(t, func() bool { return calls.Load() == 2 }, 5*time.Second, 5*time.Millisecond)
	assert.Never(t, func() bool { return calls.Load() > 2 }, 200*time.Millisecond, 10*time.Millisecond,
		"notifications during a reload give one more pass")
}
