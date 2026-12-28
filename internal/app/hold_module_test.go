package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// A module of a held server asks Host.Held and learns when the server begins to
// act. Init is earlier than the decision: there the answer is false.
func TestHostHeld(t *testing.T) {
	pool, _ := dbtest.New(t)
	var ran atomic.Int64
	var host sdk.Host
	inInit := true
	mod := workModule(1, &ran, &host, noHook)
	init := mod.Init
	mod.Init = func(ctx context.Context, h sdk.Host) error {
		inInit = h.Held()
		return init(ctx, h)
	}
	s := startHeld(t, pool, []sdk.Module{mod}, nil)
	assert.False(t, inInit)
	assert.True(t, host.Held())

	s.release()
	require.Eventually(t, func() bool { return !host.Held() }, 10*time.Second, 50*time.Millisecond)
	s.stop(t)
}
