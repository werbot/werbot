package migrations_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationAuditSinkKindRegistry: 00580 lets audit_sink.kind be any
// kind name and adds the leef format; cef stays syslog only. Down deletes
// module-kind and leef sinks and restores the phase 3 checks.
func TestMigrationAuditSinkKindRegistry(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	pr := provider22(t, owner)
	insert := func(name, kind, format string) error {
		_, err := pool.Exec(ctx, `INSERT INTO audit_sink (org_id, name, kind, format, categories)
			VALUES ($1, $2, $3, $4, '{audit}')`, f.OrgID, name, kind, format)
		return err
	}

	require.NoError(t, insert("splunk", "splunk_hec", "ocsf"), "module kind")
	require.NoError(t, insert("qradar", "qradar", "leef"), "leef format")
	require.NoError(t, insert("hook", "webhook", "native"), "core kind")
	violates(t, insert("bad", "Bad Kind", "ocsf"), "23514", "audit_sink_kind_check")
	violates(t, insert("long", "a234567890123456789012345678901234", "ocsf"), "23514", "audit_sink_kind_check")
	violates(t, insert("xml", "webhook", "xml"), "23514", "audit_sink_format_check")
	violates(t, insert("cef", "webhook", "cef"), "23514", "audit_sink_check")

	_, err := pr.DownTo(ctx, 560)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM audit_sink`), "only the core sink survives down")
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM audit_sink WHERE kind = 'webhook'`))
	violates(t, insert("splunk", "splunk_hec", "ocsf"), "23514", "audit_sink_kind_check")
	violates(t, insert("leef", "syslog", "leef"), "23514", "audit_sink_format_check")

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	require.NoError(t, insert("splunk", "splunk_hec", "ocsf"), "up again")
}
