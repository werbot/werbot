package modules

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/recordings"
)

// lockHook locks every recording until a fixed time and holds every one.
type lockHook struct{ finishes int }

func (h *lockHook) OnFinish(context.Context, recordings.Recording) (time.Time, error) {
	h.finishes++
	return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), nil
}
func (h *lockHook) Held(context.Context, recordings.Recording) (bool, error) { return true, nil }
func (h *lockHook) HoldWindows(context.Context) ([]recordings.Window, error) { return nil, nil }

// lockModule "m" of feature worm adds hook in Init (unless nil) and keeps its Host in *h.
func lockModule(h *sdk.Host, hook recordings.LockHook) sdk.Module {
	return sdk.Module{Name: "m", Features: []sdk.Feature{sdk.FeatureWORM}, Init: func(_ context.Context, host sdk.Host) error {
		*h = host
		if hook != nil {
			host.AddRecordingLock(hook)
		}
		return nil
	}}
}

func TestHostRecordingLock(t *testing.T) {
	r := recordings.Recording{OrgID: uuid.New(), SessionID: uuid.New()}
	store := session.NewRecordings(nil, session.StaticStores(recstore.NewFS(t.TempDir()), "fs"), nil, nil, nil, nil).ModuleStore()

	t.Run("grant", func(t *testing.T) {
		locks, hook, g := session.NewLocks(), &lockHook{}, grants{sdk.FeatureWORM: {Enforce: true, Configure: true}}
		var h sdk.Host
		newTestHost(t, Config{Locks: locks, Recordings: store}, g, lockModule(&h, hook))
		require.True(t, locks.Any())
		until, err := locks.OnFinish(t.Context(), r)
		require.NoError(t, err)
		assert.False(t, until.IsZero(), "positive control: the enforced module locks")
		assert.Equal(t, 1, hook.finishes)

		g[sdk.FeatureWORM] = sdk.Grant{}
		until, err = locks.OnFinish(t.Context(), r)
		require.NoError(t, err)
		assert.True(t, until.IsZero(), "the grant is read on every call")
		assert.Equal(t, 1, hook.finishes, "no OnFinish without the grant")
		held, err := locks.Held(t.Context(), r)
		require.NoError(t, err)
		assert.True(t, held, "holds are asked without the grant")

		assert.Equal(t, "fs", h.Recordings().Kind())
		assert.PanicsWithValue(t, "sdk: AddRecordingLock called outside Init", func() { h.AddRecordingLock(hook) })
	})

	t.Run("refused", func(t *testing.T) {
		var h sdk.Host
		locks := session.NewLocks()
		assert.PanicsWithValue(t, "sdk: nil recording lock hook", func() {
			newTestHost(t, Config{Locks: locks, Recordings: store}, grants{}, sdk.Module{Name: "m", Init: func(_ context.Context, host sdk.Host) error {
				host.AddRecordingLock(nil)
				return nil
			}})
		})
		assert.False(t, locks.Any())
		newTestHost(t, Config{Locks: locks}, grants{}, lockModule(&h, nil))
		assert.PanicsWithValue(t, "sdk: recordings store not served", func() { h.Recordings() })
	})
}
