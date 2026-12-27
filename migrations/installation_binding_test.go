package migrations_test

import (
	"io/fs"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/migrations"
)

const installationOID = "SELECT 'installation'::regclass::oid::bigint"

// TestMigrationInstallationBinding: up, down and up again; no installation has marks
// after the update, so its first server records them.
func TestMigrationInstallationBinding(t *testing.T) {
	owner := ownerDB(t)
	pr := provider22(t, owner)
	columns := func() int64 {
		return one[int64](t, owner, "SELECT count(*) FROM information_schema.columns WHERE table_name = 'installation' AND column_name IN ('bound_to', 'stopped')")
	}
	assert.EqualValues(t, 2, columns())
	_, err := pr.DownTo(t.Context(), 871)
	require.NoError(t, err)
	assert.Zero(t, columns())
	assert.EqualValues(t, 1, one[int64](t, owner, "SELECT count(*) FROM installation"))
	_, err = pr.UpTo(t.Context(), 872)
	require.NoError(t, err)
	assert.True(t, one[bool](t, owner, "SELECT bound_to IS NULL AND stopped IS NULL FROM installation"))
}

// TestInstallationTableKeepsOID: the number of the table installation is one of the
// marks by which a server knows its database. A migration that makes the table anew stops
// every installation at its update until an operator confirms it.
func TestInstallationTableKeepsOID(t *testing.T) {
	owner := ownerDB(t)
	pr := provider22(t, owner)
	_, err := pr.DownTo(t.Context(), 460)
	require.NoError(t, err)
	before := one[int64](t, owner, installationOID)
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before, one[int64](t, owner, installationOID), "all migrations after 00460")
	for _, sql := range []string{"VACUUM FULL installation", "REINDEX TABLE installation"} {
		_, err := owner.Exec(t.Context(), sql)
		require.NoError(t, err)
		assert.Equal(t, before, one[int64](t, owner, installationOID), sql)
	}
	_, err = owner.Exec(t.Context(), "CREATE TABLE other (LIKE installation); DROP TABLE installation; ALTER TABLE other RENAME TO installation")
	require.NoError(t, err)
	assert.NotEqual(t, before, one[int64](t, owner, installationOID), "control")
}

var newInstallationTable = regexp.MustCompile(`(?i)(CREATE|DROP)\s+TABLE\s+(IF\s+(NOT\s+)?EXISTS\s+)?(public\.)?installation\b|RENAME\s+TO\s+installation\b`)

// No migration but 00460 makes, drops or replaces the table, a Down included.
func TestNoMigrationMakesInstallationAnew(t *testing.T) {
	files, err := fs.Glob(migrations.FS, "*.sql")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	var found []string
	for _, f := range files {
		sql, err := fs.ReadFile(migrations.FS, f)
		require.NoError(t, err)
		if newInstallationTable.Match(sql) {
			found = append(found, f)
		}
	}
	assert.Equal(t, []string{"00460_installation_license.sql"}, found, "the marks of an installation (internal/system/binding.go) have the number of this table")
}
