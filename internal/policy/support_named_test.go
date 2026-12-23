package policy

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestNameSupport: a command rule names a person of support, and a command is tried
// as this person, while the access runs; once it has expired neither is possible,
// also before the membership is removed.
func TestNameSupport(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	support, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.org, Name: "a"})
	dbtest.GrantSupport(t, e.pool, request)
	dbtest.Unchanged(t, e.pool, dbtest.NewFullTenant(t, e.pool, "b").ID)
	rule := func(name string) error {
		_, err := e.svc.CreateCommandRule(e.ctx, e.org, CommandRuleInput{Name: name, Subjects: Subjects{Users: []uuid.UUID{support}},
			Selector: Selector{ResourceIDs: []uuid.UUID{r}}, Classes: []string{"destructive"}, Effect: "deny"})
		return err
	}
	require.NoError(t, rule("running"))
	require.NoError(t, e.svc.requireMember(e.ctx, e.org, support))

	_, err := e.sys.Exec(e.ctx, "UPDATE membership SET created_at = now() - interval '1 hour', expires_at = now() - interval '1 second' WHERE user_id = $1", support)
	require.NoError(t, err)
	assert.ErrorIs(t, rule("expired"), apperr.ErrInvalidArgument)
	assert.ErrorIs(t, e.svc.requireMember(e.ctx, e.org, support), apperr.ErrNotFound)
	assert.NoError(t, e.svc.requireMember(e.ctx, e.org, e.owner), "a member")
}
