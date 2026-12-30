package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestNameSupport: the customer names a person of support in a binding and in an
// approval policy while the access runs. Once it has expired nobody is there to name,
// also before the membership is removed.
func TestNameSupport(t *testing.T) {
	e := setup(t)
	r := dbtest.Resource(t, e.pool, e.org, "web", nil)
	support, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.org, Name: "a"})
	dbtest.GrantSupport(t, e.pool, request)
	dbtest.Unchanged(t, e.pool, dbtest.NewFullTenant(t, e.pool, "b").ID)
	name := func(policy string) (binding, pol error) {
		_, binding = e.svc.Create(e.ctx, e.org, access.CreateInput{SubjectType: "user", SubjectID: support, ResourceID: &r})
		p := e.policy(t)
		p.Name, p.Requesters = policy, access.Subjects{Users: []uuid.UUID{support}}
		_, pol = e.svc.CreateApprovalPolicy(e.ctx, e.principal(), p)
		return binding, pol
	}
	binding, pol := name("running")
	require.NoError(t, binding)
	require.NoError(t, pol)

	_, err := e.pool.Exec(bg, "UPDATE membership SET created_at = now() - interval '1 hour', expires_at = now() - interval '1 second' WHERE user_id = $1", support)
	require.NoError(t, err)
	binding, pol = name("expired")
	assert.ErrorIs(t, binding, apperr.ErrInvalidArgument)
	assert.ErrorIs(t, pol, apperr.ErrInvalidArgument)
	assert.Equal(t, 1, count(t, e, e.org), "the binding made while the access ran")
}
