package orglife

import (
	"testing"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestDeleteWithSupport: an organization is not that of an instance admin because one
// supports it for a time, so its deletion takes away nobody who manages the installation.
func TestDeleteWithSupport(t *testing.T) {
	r := newLifeRig(t)
	// Nobody manages the installation from B: its admin signs in through the provider only.
	dbtest.User(t, r.sys, r.b.ID, principal.RoleOwner)
	r.exec(t, "UPDATE membership SET role = 'admin' WHERE org_id = $1 AND user_id = $2", r.b.ID, r.b.Owner)
	r.exec(t, "UPDATE org_setting SET sso_enforced = true WHERE org_id = $1", r.b.ID)
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.a.Member)
	r.refused(t, refusedLastOfAdmin, "a member of A manages the installation")

	r.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", r.a.Member)
	_, request := dbtest.NewSupport(t, r.pool, r.a)
	dbtest.GrantSupport(t, r.pool, request)
	dbtest.Unchanged(t, r.pool, r.b.ID)
	r.deletes(t, month, "support of A does not")
}
