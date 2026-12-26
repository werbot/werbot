package orglife

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// checks is how many checks of the bucket of org are counted.
func (r *storesRig) checks(t *testing.T, org uuid.UUID) int64 {
	t.Helper()
	return one[int64](t, r.rig, "SELECT coalesce(sum(count), 0)::bigint FROM rate_limit WHERE key = $1", "org_storage:"+org.String())
}

// TestSetStorageCheckLimit: an organization checks its bucket 30 times an hour; the next
// check asks nothing of the bucket and changes nothing. Only checks count, and only for
// the organization that makes them.
func TestSetStorageCheckLimit(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	r.set(t, r.a, r.fake.settings())
	assert.EqualValues(t, 1, r.checks(t, r.a.ID))

	for _, role := range []string{principal.RoleAdmin, principal.RoleMember} {
		_, err := r.storage.Set(as(t, r.a, role), r.fake.settings(), testSecret)
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, role)
	}
	r.allow = func(context.Context, uuid.UUID) error { return apperr.ErrFailedPrecondition }
	_, err := r.storage.Set(owner(t, r.a), r.fake.settings(), testSecret)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	r.allow = nil
	_, err = r.storage.Set(owner(t, r.a), StorageSettings{Endpoint: "http://plain"}, testSecret)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.EqualValues(t, 1, r.checks(t, r.a.ID), "no check was made")

	r.exec(t, "UPDATE rate_limit SET count = 29 WHERE key = $1", "org_storage:"+r.a.ID.String())
	r.set(t, r.a, r.fake.settings()) // the 30th
	row, seen := r.row(t, r.a.ID), len(r.fake.lines())
	in := r.fake.settings()
	in.Prefix = "new/"
	_, err = r.storage.Set(owner(t, r.a), in, testSecret)
	err = apperr.ToConnect(err)
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	require.ErrorContains(t, err, "too many checks of the bucket, try again later")
	assert.Equal(t, row, r.row(t, r.a.ID))
	assert.Len(t, r.fake.lines(), seen)

	r.set(t, r.b, r.fake.settings())
	assert.EqualValues(t, 1, r.checks(t, r.b.ID))

	seen = len(r.fake.lines())
	r.exec(t, "UPDATE rate_limit SET count = 2147483647 WHERE key = $1", "org_storage:"+r.b.ID.String()) // one more is an error
	_, err = r.storage.Set(owner(t, r.b), in, testSecret)
	require.Error(t, err, "a counter that fails refuses")
	assert.Len(t, r.fake.lines(), seen)
}
