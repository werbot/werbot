//go:build !upgrade

package upgrade_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/test/upgrade"
)

// TestPoll uses Poll as another module's upgrade stand does (EE): it stops
// at the first nil and, after the timeout, returns cond's last error.
func TestPoll(t *testing.T) {
	calls := 0
	require.NoError(t, upgrade.Poll(5*time.Second, func(context.Context) error {
		if calls++; calls < 2 {
			return errors.New("not yet")
		}
		return nil
	}))
	assert.Equal(t, 2, calls, "one retry after the first error")

	last := errors.New("still down")
	start := time.Now()
	err := upgrade.Poll(600*time.Millisecond, func(context.Context) error { return last })
	require.ErrorIs(t, err, last)
	assert.EqualError(t, err, "after 600ms: still down")
	assert.GreaterOrEqual(t, time.Since(start), 600*time.Millisecond)
}
