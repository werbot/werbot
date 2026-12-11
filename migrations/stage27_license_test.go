package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationInstallationLicense: 00460 creates the single installation
// row and the license table of at most one row, and goes down and up again.
func TestMigrationInstallationLicense(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM installation WHERE active_users = 0 AND active_agents = 0 AND usage_at IS NULL"))
	_, err := pool.Exec(ctx, "INSERT INTO installation DEFAULT VALUES")
	pgCode(t, err, "23505")

	const ins = `INSERT INTO license (id, payload, signature, kid, state, uploaded_by) VALUES ($1, '\x7b7d', $2, 'k', $3, $4)`
	sig := make([]byte, 64)
	_, err = pool.Exec(ctx, ins, "lic-1", sig, "valid", f.OwnerID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, ins, "lic-2", sig, "valid", nil)
	pgCode(t, err, "23505")
	_, err = pool.Exec(ctx, "DELETE FROM license")
	require.NoError(t, err)
	for _, bad := range []struct {
		id    string
		sig   []byte
		state string
	}{{"", sig, "valid"}, {strings.Repeat("i", 129), sig, "valid"}, {"lic", sig[:63], "valid"}, {"lic", sig, "none"}} {
		_, err = pool.Exec(ctx, ins, bad.id, bad.sig, bad.state, nil)
		pgCode(t, err, "23514")
	}

	pr := provider22(t, pool)
	_, err = pr.DownTo(ctx, 459)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM information_schema.tables WHERE table_name IN ('installation', 'license')"))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM installation"))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM license"))
}
