package app

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestPurgeLeaveStorageCommand: the command of the operator gives a former storage up and says
// what stays there; without a flag, or with one that is wrong, it changes nothing.
func TestPurgeLeaveStorageCommand(t *testing.T) {
	t.Parallel()
	pool, url := dbtest.New(t)
	sys, a := dbtest.SystemPool(t, pool), dbtest.NewTenant(t, pool, "a")
	var email string
	require.NoError(t, sys.QueryRow(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1 RETURNING email", a.Admin).Scan(&email))
	_, err := sys.Exec(t.Context(), `UPDATE organization SET state = 'pending_deletion', purge_after = now(), purge_started_at = now(),
		purge_report = '{"stores": {"s3": {"recordings": 2, "exports": 1, "prefixes": ["x/"]}}}' WHERE id = $1`, a.ID)
	require.NoError(t, err)
	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		err := Run(t.Context(), append([]string{"purge-leave-storage"}, args...),
			env(map[string]string{"WERBOT_DATABASE_URL": url, "WERBOT_PUBLIC_URL": testPublicURL, "WERBOT_SECRET_KEY": testSecretKey}), &out)
		return out.String(), err
	}
	_, err = run("--organization", a.ID.String(), "--storage", "s3")
	require.ErrorContains(t, err, `"by" not set`)
	_, err = run("--organization", "x", "--storage", "s3", "--by", email)
	require.ErrorContains(t, err, "--organization: ")
	_, err = run("--organization", a.ID.String(), "--storage", "fs", "--by", email)
	require.ErrorContains(t, err, `does not wait for a storage "fs"`)
	help, err := run("--help")
	require.NoError(t, err)
	assert.Contains(t, help, "A storage that got another name")
	out, err := run("--organization", a.ID.String(), "--storage", "s3", "--by", email)
	require.NoError(t, err)
	assert.Equal(t, `Left in storage "s3": 2 recordings and 1 exports under x/. Nothing there was deleted. The purge goes on without it at its next run.`+"\n", out)
	var by string
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT purge_report->'left'->'s3'->>'by' FROM organization WHERE id = $1", a.ID).Scan(&by))
	assert.Equal(t, a.Admin.String(), by)
	bound, stopped := recordedMarks(t, sys)
	assert.Empty(t, bound+stopped, "only a server records where it runs")
}
