package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// The stop of a server does not hang before, during and after the release, and
// nothing starts once it began.
func TestHoldShutdown(t *testing.T) {
	t.Run("before", func(t *testing.T) {
		pool, _ := dbtest.New(t)
		s := startHeld(t, pool, nil, nil)
		s.stop(t)
		s.release()
		assert.False(t, riverRan(t, pool))
	})
	t.Run("during", func(t *testing.T) { // serve waits for the start and stops River after it
		pool, _ := dbtest.New(t)
		var ran atomic.Int64
		var host sdk.Host
		starting, goOn := make(chan struct{}), make(chan struct{})
		s := startHeld(t, pool, []sdk.Module{workModule(1, &ran, &host, func(context.Context) { close(starting); <-goOn })}, nil)
		s.release()
		<-starting
		require.True(t, riverRan(t, pool), "control: River runs")
		s.cancel()
		select {
		case <-s.done:
			t.Error("serve returned while the start was under way")
		case <-time.After(2 * time.Second):
		}
		close(goOn)
		assert.NoError(t, s.ended(t))
	})
	t.Run("after", func(t *testing.T) {
		pool, _ := dbtest.New(t)
		s := startHeld(t, pool, nil, nil)
		s.release()
		require.Eventually(t, func() bool { return riverRan(t, pool) }, 10*time.Second, 50*time.Millisecond)
		s.stop(t)
	})
	t.Run("released_while_draining", func(t *testing.T) { // the embedded gateway still ends its sessions
		pool, _ := dbtest.New(t)
		draining, goOn := make(chan struct{}), make(chan struct{})
		t.Cleanup(func() { embeddedGateway = runEmbeddedGateway })
		embeddedGateway = func(ctx context.Context, _ config.Config, _ func(string) string, _ net.Listener, _ *pgxpool.Pool, _ []sdk.Module,
			_ *inventory.Gateways, _ *metrics.Registry, _ *slog.Logger) error {
			<-ctx.Done()
			close(draining)
			<-goOn
			return nil
		}
		s := startHeld(t, pool, nil, func(o *serveOpts) {
			o.WithGateway, o.Getenv = true, env(map[string]string{"WERBOT_GATEWAY_SSH_ADDR": "127.0.0.1:0"})
		})
		s.cancel()
		<-draining
		s.release()
		time.Sleep(time.Second)
		assert.False(t, riverRan(t, pool))
		close(goOn)
		assert.NoError(t, s.ended(t))
	})
	t.Run("released_while_stopping", func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		h := newHold(func(ctx context.Context) bool { <-ctx.Done(); return true })
		require.NoError(t, h.start(ctx, func() error { t.Error("started"); return nil }))
		stop()
		h.settle(t.Context())
		assert.True(t, h.held())
	})
	t.Run("stuck_start", func(t *testing.T) { // the limit of the stop ends the wait
		stuck := make(chan struct{})
		defer close(stuck)
		h := newHold(func(context.Context) bool { return true })
		require.NoError(t, h.start(t.Context(), func() error { <-stuck; return errors.New("late") }))
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		h.settle(ctx)
		assert.True(t, h.held())
	})
}
