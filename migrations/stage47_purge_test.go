package migrations_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationPurgeReport: an organization has no report after the upgrade. Down
// refuses while a purge is under way, whose report names what it leaves, and
// changes nothing then.
func TestMigrationPurgeReport(t *testing.T) {
	d := newRLSDB(t)
	sys, owner := dbtest.SystemPool(t, d.login), dbtest.OwnerPool(t, d.login)
	pr := provider22(t, owner)
	org := dbtest.Org(t, sys)
	_, err := pr.DownTo(t.Context(), 864)
	require.NoError(t, err)
	const columns = "SELECT count(*) FROM information_schema.columns WHERE table_name = 'organization' AND column_name = 'purge_report'"
	assert.Zero(t, count22(t, owner, columns))
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.True(t, one[bool](t, sys, "SELECT purge_report IS NULL FROM organization WHERE id = $1", org))

	_, err = sys.Exec(t.Context(), `UPDATE organization SET state = 'pending_deletion', purge_after = now(), purge_started_at = now(),
		purge_report = '{"rows": 1}' WHERE id = $1`, org)
	require.NoError(t, err)
	_, err = pr.DownTo(t.Context(), 864)
	require.ErrorContains(t, err, "a purge has begun")
	assert.Equal(t, `{"rows": 1}`, one[string](t, sys, "SELECT purge_report::text FROM organization WHERE id = $1", org))
}
