package system_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestLicenseMailRecipients: the license mails, which carry the expiry, the
// limits and the usage, go to the enabled instance admins, owners or not,
// and not to owners without the flag. Without an enabled instance admin they
// go to the enabled owners of every organization.
func TestLicenseMailRecipients(t *testing.T) {
	for name, tc := range map[string]struct {
		admins, disabled, want []string
		support                bool // an instance admin has access to the organization for a time
	}{
		"an owner is the instance admin":         {admins: []string{"owner"}, want: []string{"owner"}},
		"a member is the instance admin":         {admins: []string{"member"}, want: []string{"member"}},
		"one of two instance admins is disabled": {admins: []string{"owner", "member"}, disabled: []string{"owner"}, want: []string{"member"}},
		"no instance admin":                      {disabled: []string{"owner2"}, want: []string{"owner", "other org's owner"}},
		"the only instance admin is disabled": {admins: []string{"member"}, disabled: []string{"member"},
			want: []string{"owner", "owner2", "other org's owner"}},
		"support is no admin of its own":   {support: true, want: []string{"owner", "owner2", "other org's owner"}},
		"support beside an instance admin": {admins: []string{"member"}, support: true, want: []string{"member"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newJobEnv(t)
			other := dbtest.Org(t, e.pool)
			people := map[string]uuid.UUID{"owner": e.f.OwnerID, "member": e.f.MemberID,
				"owner2":            dbtest.User(t, e.pool, e.f.OrgID, principal.RoleOwner),
				"other org's owner": dbtest.User(t, e.pool, other, principal.RoleOwner)}
			for _, who := range tc.admins {
				e.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", people[who])
			}
			for _, who := range tc.disabled {
				e.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'manual' WHERE user_id = $1", people[who])
			}
			if tc.support {
				_, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.f.OrgID, Name: "a"})
				dbtest.GrantSupport(t, e.pool, request)
			}
			var want []string
			for _, who := range tc.want {
				want = append(want, e.email(t, people[who]))
			}
			for _, id := range []uuid.UUID{e.f.OwnerID, e.f.MemberID} { // two active people, over the limit
				e.exec(t, "INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, $2, 'human', $3)", e.f.OrgID, e.now, id)
			}
			e.store(t, func(l *license.Payload) {
				l.ExpiresAt, l.Limits = e.now.AddDate(0, 0, 20), license.Limits{ActiveUsers: 1}
			})

			dbtest.Unchanged(t, e.pool, other)
			for template, run := range map[string]func() error{
				"license_expiring":   func() error { return e.jobs.Check(t.Context()) },
				"license_over_limit": func() error { return e.jobs.Usage(t.Context()) },
			} {
				require.NoError(t, run())
				var got []string
				for _, m := range e.mails() {
					assert.Equal(t, template, m.Template)
					got = append(got, m.To)
				}
				assert.ElementsMatch(t, want, got, template)
			}
		})
	}
}
