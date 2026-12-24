package orglife

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/recordings"
)

// TestPurgedNamesWhoAsked: organization.purged has who asked for the deletion and
// when, also when the account is gone, the purge is cut off and another server ends
// it. After a restore it is the newest request. B stays as it is.
func TestPurgedNamesWhoAsked(t *testing.T) {
	for name, c := range map[string]struct{ restored, byAdmin, accountGone, cutOff bool }{
		"an owner":                             {},
		"an owner whose account is gone later": {accountGone: true, cutOff: true},
		"an instance admin":                    {byAdmin: true, cutOff: true},
		"restored and deleted again":           {restored: true, byAdmin: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			r.exec(t, "UPDATE organization SET state = 'active', purge_after = NULL WHERE id = $1", r.a.ID)
			life := NewLifecycle(r.pool, r.stores, func(context.Context) ([]recordings.Window, error) { return nil, nil },
				func(context.Context, pgx.Tx, uuid.UUID) error { return nil }, &supportCalls{}, slog.New(slog.DiscardHandler))
			asked := r.a.Owner
			admin := ownerOf(r.b)
			admin.InstanceAdmin = true
			if c.restored {
				_, err := life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
				require.NoError(t, err)
				require.NoError(t, life.Resume(t.Context(), admin, r.a.ID))
			}
			before := one[time.Time](t, r.rig, "SELECT clock_timestamp()")
			var err error
			if c.byAdmin {
				asked = r.b.Owner
				_, err = life.DeleteByAdmin(t.Context(), admin, r.a.ID)
			} else {
				_, err = life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
			}
			require.NoError(t, err)
			after := one[time.Time](t, r.rig, "SELECT clock_timestamp()")
			if c.accountGone {
				r.exec(t, "DELETE FROM users WHERE id = $1", asked)
			}
			r.due(t, r.a)
			others := r.others(t)

			if c.cutOff {
				r.hooks = []purgeTestHook{{module: "a", do: func(context.Context, uuid.UUID) error { return errors.New("down") }}}
				require.False(t, r.run(t))
				require.True(t, r.begun(t), "cut off in the middle")
				r.hooks, r.purger = nil, r.newPurger(r.replica(t, "s3"))
			}
			require.False(t, r.run(t))
			require.True(t, r.gone(t), r.log.String())

			data := r.purged(t)
			assert.Equal(t, asked.String(), data["deleted_by"])
			at, err := time.Parse(time.RFC3339Nano, data["deleted_at"].(string))
			require.NoError(t, err)
			assert.WithinRange(t, at, before, after)
			assert.Equal(t, others, r.others(t))
		})
	}
}
