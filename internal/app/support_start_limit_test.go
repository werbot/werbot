package app

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// TestSupportStartsAtOnce: 64 starts of support at once, whose decisions do not come to an
// end, do not hold up a regular member: two are decided, the others wait. One that waits
// gives up with its call, and one that is decided leaves its place when its caller goes.
func TestSupportStartsAtOnce(t *testing.T) {
	s := newSupportPolicy(t)
	s.bindStaff(t)
	server := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Sessions
	start := func(ctx context.Context, user uuid.UUID) error {
		_, err := server.Start(ctx, s.starts(user, "exec"))
		return err
	}
	starts := func(n int) (stop context.CancelFunc, gone func()) {
		ctx, cancel := context.WithCancel(t.Context())
		errs := make(chan error, n)
		for range n {
			go func() { errs <- start(ctx, s.staff) }()
		}
		return cancel, func() {
			t.Helper()
			for range n {
				select {
				case err := <-errs:
					assert.ErrorIs(t, err, context.Canceled)
				case <-time.After(30 * time.Second):
					require.Fail(t, "a start outlives its call")
				}
			}
		}
	}
	member := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		require.NoError(t, start(ctx, s.f.MemberID), "a regular member")
	}

	gate := s.gate(t, "custom_policy") // read by each decision, not by the start of a member
	stopDecided, decidedGone := starts(maxDeciding)
	require.Eventually(t, func() bool { return gate.waiting(t) == maxDeciding }, 30*time.Second, 5*time.Millisecond)
	stopWaiting, waitingGone := starts(64 - maxDeciding)
	for range 20 {
		member()
	}
	assert.Equal(t, maxDeciding, gate.waiting(t), "decisions at once")

	stopWaiting()
	waitingGone()
	assert.Equal(t, maxDeciding, gate.waiting(t), "the first two are still decided")
	stopDecided()
	decidedGone()
	gate.open(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for range maxDeciding + 1 {
		require.NoError(t, start(ctx, s.staff), "every place is free again")
	}
}
