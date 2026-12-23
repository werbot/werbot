package migrations_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestInstallationSetupMark: the migration closes the setup of an installation that
// has an account or an organization and leaves an empty one open.
func TestInstallationSetupMark(t *testing.T) {
	for name, tc := range map[string]struct {
		seed string
		want bool
	}{
		"empty":                {},
		"organization alone":   {seed: "org", want: true},
		"account alone":        {seed: "user", want: true},
		"account with its own": {seed: "both", want: true},
	} {
		t.Run(name, func(t *testing.T) {
			owner := ownerDB(t)
			pool := rowsPool(t, owner)
			pr := provider22(t, owner)
			_, err := pr.DownTo(t.Context(), 864)
			require.NoError(t, err)
			if tc.seed != "" {
				org := dbtest.Org(t, pool)
				if tc.seed != "org" {
					dbtest.User(t, pool, org, principal.RoleOwner)
				}
				if tc.seed == "user" {
					_, err = pool.Exec(t.Context(), "DELETE FROM organization")
					require.NoError(t, err)
				}
			}
			_, err = pr.UpTo(t.Context(), 866)
			require.NoError(t, err)
			assert.Equal(t, tc.want, one[bool](t, pool, "SELECT setup_at IS NOT NULL FROM installation"))
		})
	}
}
