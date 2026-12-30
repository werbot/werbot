package orglife

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestLeaveStorage: an instance admin gives up a former storage of the installation, once
// the purge waits for it, and the next run ends the purge. Both events say who did
// it and what stays there. Nobody else can, and no other storage.
func TestLeaveStorage(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	admin := one[string](t, r.rig, "SELECT email FROM users WHERE id = $1", r.b.Owner)
	leave := func(org uuid.UUID, store, email string) error {
		t.Helper()
		_, err := LeaveStorage(t.Context(), r.pool, org, store, email)
		return err
	}
	r.exec(t, "UPDATE recording SET store = 'fs' WHERE org_id = $1", r.a.ID)
	r.exec(t, "UPDATE org_export SET store = 'org:0123456789abcdef0123456789abcdef' WHERE org_id = $1", r.a.ID)
	require.ErrorIs(t, leave(r.a.ID, "fs", admin), apperr.ErrNotFound, "no purge has begun")
	r.holds = func(look int) ([]recordings.Window, error) {
		if look > 2 {
			return nil, errors.New("no answer")
		}
		return nil, nil
	}
	require.False(t, r.run(t))
	require.True(t, r.begun(t))
	require.ErrorIs(t, leave(r.a.ID, s3Place(r.fake), admin), apperr.ErrFailedPrecondition, "the purge empties the one in use")
	r.holds = nil
	r.events(t)
	require.False(t, r.run(t))
	require.Equal(t, []string{blocked + "former_storage"}, r.events(t))

	require.ErrorIs(t, leave(r.b.ID, "fs", admin), apperr.ErrNotFound)
	for _, store := range []string{"s3", s3Place(r.fake), "", "org:0123456789abcdef0123456789abcdef"} {
		require.ErrorIs(t, leave(r.a.ID, store, admin), apperr.ErrFailedPrecondition, store)
	}
	for _, email := range []string{"", "nobody@example.test", one[string](t, r.rig, "SELECT email FROM users WHERE id = $1", r.a.Owner)} {
		require.ErrorIs(t, leave(r.a.ID, "fs", email), apperr.ErrPermissionDenied, email)
	}
	require.False(t, r.run(t))
	require.False(t, r.gone(t))
	require.Empty(t, r.events(t))

	r.exec(t, `UPDATE organization SET purge_report = purge_report || '{"left": {"earlier": {"by": "00000000-0000-0000-0000-000000000000"}}}' WHERE id = $1`, r.a.ID)
	where, err := LeaveStorage(t.Context(), r.pool, r.a.ID, "fs", " "+admin+" ")
	require.NoError(t, err)
	assert.Equal(t, "1 recordings and 0 exports under orgs/"+r.a.ID.String()+"/ and "+r.a.ID.String()+"/", where)
	require.ErrorIs(t, leave(r.a.ID, "fs", admin), apperr.ErrFailedPrecondition, "twice")
	assert.Equal(t, "earlier fs", one[string](t, r.rig, "SELECT string_agg(k, ' ' ORDER BY k) FROM organization, jsonb_object_keys(purge_report->'left') k WHERE id = $1", r.a.ID))
	assert.Equal(t, map[string]any{"org_id": r.a.ID.String(), "name": r.a.Name, "store": "fs", "recordings": 1.0, "exports": 0.0, "via": "werbot-server",
		"prefixes": []any{"orgs/" + r.a.ID.String() + "/", r.a.ID.String() + "/"}},
		one[map[string]any](t, r.rig, "SELECT data FROM audit_event WHERE action = 'organization.purge_storage_left' AND org_id IS NULL AND actor_user_id = $1", r.b.Owner))
	require.False(t, r.run(t))
	r.requirePurged(t)
	assert.Equal(t, r.b.Owner.String(), leftIn(t, r, 0, 2)["left_by"].(map[string]any)["by"])
}
