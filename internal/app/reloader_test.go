package app

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeoIPReloaderSingleFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var running, peak, calls atomic.Int32
	release := make(chan struct{})
	kick, _ := reloader(ctx, "geoip", func(context.Context) error {
		calls.Add(1)
		if n := running.Add(1); n > peak.Load() {
			peak.Store(n)
		}
		<-release
		running.Add(-1)
		return errors.New("broken")
	}, slog.New(slog.DiscardHandler))

	kick("")
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, time.Millisecond)
	for range 10 {
		kick("") // never blocks while a reload runs
	}
	close(release)
	require.Eventually(t, func() bool { return calls.Load() == 2 && running.Load() == 0 }, 5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(2), calls.Load(), "triggers during a reload give one more pass")
	assert.Equal(t, int32(1), peak.Load())
}

// The reload after the first LISTEN is deliberate: it closes the window
// between newServices and LISTEN, and an unchanged month costs one small query.
// The license reloads too: a lost werbot_license_changed would keep stale grants.
// So do the AS keys: a lost werbot_oauth_key_changed would keep a stale key set.
func TestOnReconnectReloadsGeoIP(t *testing.T) {
	var resyncs, reloads, licenses, keys int
	on := onReconnect(func() { resyncs++ }, func(string) { reloads++ }, func(string) { licenses++ }, func(string) { keys++ })
	on()
	on()
	on()
	assert.Equal(t, 3, resyncs)
	assert.Equal(t, 3, reloads)
	assert.Equal(t, 3, licenses)
	assert.Equal(t, 3, keys)
}

func TestGeoIPReloaderWaitsForReload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	kick, done := reloader(ctx, "geoip", func(context.Context) error {
		close(entered)
		<-release
		return nil
	}, slog.New(slog.DiscardHandler))
	kick("")
	<-entered
	cancel()
	select {
	case <-done:
		t.Fatal("done closed while a reload ran")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("done not closed after the reload returned")
	}
}
