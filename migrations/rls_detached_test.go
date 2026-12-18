package migrations_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
)

// TestDropDetachedPartition: werbot_drop_month_partition drops a monthly table
// detached from its parent (audit retention detaches first) and an attached
// partition; a table of that name attached to the other parent, a
// partitioned table of that name and an unknown name are refused and stay;
// werbot_app may not call it (Ruling C8).
func TestDropDetachedPartition(t *testing.T) {
	d := newRLSDB(t)
	require.NoError(t, d.as(t, db.RoleSystem, "SELECT werbot_month_partitions('audit_event', '2092-01-15', '2092-02-15')"))
	d.ddl(t, "ALTER TABLE audit_event DETACH PARTITION audit_event_209201")
	require.Zero(t, one[int](t, d.login, partitionsOf, "audit_event", "audit_event_209201"), "control: detached")
	assert.Equal(t, "42501", sqlState(d.as(t, db.RoleApp, "SELECT werbot_drop_month_partition('audit_event_209201')")))
	assert.True(t, exists(t, d, "audit_event_209201"), "werbot_app dropped nothing")

	require.NoError(t, d.as(t, db.RoleSystem, "SELECT werbot_drop_month_partition('audit_event_209201')"))
	assert.False(t, exists(t, d, "audit_event_209201"), "the detached table")
	require.NoError(t, d.as(t, db.RoleSystem, "SELECT werbot_drop_month_partition('audit_event_209202')"))
	assert.False(t, exists(t, d, "audit_event_209202"), "the attached partition")

	d.ddl(t, `CREATE TABLE audit_event_209203 (LIKE query_event INCLUDING DEFAULTS INCLUDING CONSTRAINTS);
		ALTER TABLE query_event ATTACH PARTITION audit_event_209203 FOR VALUES FROM ('2092-03-01') TO ('2092-04-01');
		CREATE TABLE audit_event_209204 (d date) PARTITION BY RANGE (d)`)
	for _, name := range []string{"audit_event_209203", "audit_event_209204", "audit_event", "audit_event_20920x"} {
		err := d.as(t, db.RoleSystem, "SELECT werbot_drop_month_partition($1)", name)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "werbot_drop_month_partition: not a partition "+name)
	}
	assert.True(t, exists(t, d, "audit_event_209203") && exists(t, d, "audit_event_209204") && exists(t, d, "audit_event"))
}
