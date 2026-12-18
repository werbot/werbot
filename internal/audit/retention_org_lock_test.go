package audit_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestRetentionDropDoesNotBlockWrites (Ruling T9-c): the detached month table
// keeps its FK to organization, so its DROP takes ACCESS EXCLUSIVE on
// organization. While a transaction that read organization is open, the DROP
// waits at most 1 s per attempt and is retried, so audit writes (their FK
// check takes ROW SHARE on organization) wait no longer than that. Once the
// reader ends, the table goes and the gap keeps the count of the cursors read
// before the detach.
func TestRetentionDropDoesNotBlockWrites(t *testing.T) {
	e := newRetEnv(t)
	a := dbtest.Org(t, e.pool)
	s := e.sink(t, a, "s", true, "audit")
	e.auditAt(t, a, "member.invite", jan10)
	e.auditAt(t, a, "member.remove", jan20)
	reader := e.hold(t, "SELECT 1 FROM organization LIMIT 1")
	done := e.runAsync(t)
	e.waitLock(t, "SELECT werbot_drop_month_partition(%", "retention waits for organization in the DROP")
	e.deliverAll(t, s)
	for range 3 {
		e.writeWithin(t, a, 2*time.Second)
	}
	require.NoError(t, reader.Rollback(t.Context()))
	wait(t, done)
	assert.False(t, e.exists(t, "audit_event_202001"))
	assert.Equal(t, int64(2), e.gaps(t, a)[key(s, "audit")].Count, "counted from the cursors read before the detach")
}

// TestRetentionDetachDoesNotBlockOrganization (Ruling T9-c): the last phase
// of DETACH … CONCURRENTLY takes SHARE ROW EXCLUSIVE on organization. While
// an organization write is open, it waits at most 1 s per attempt, so other
// organization writes wait no longer than that.
func TestRetentionDetachDoesNotBlockOrganization(t *testing.T) {
	e := newRetEnv(t)
	a, b := dbtest.Org(t, e.pool), dbtest.Org(t, e.pool)
	e.auditAt(t, a, "member.invite", jan10)
	writer := e.hold(t, "UPDATE organization SET name = name WHERE id = $1", a)
	done := e.runAsync(t)
	e.waitDetach(t)
	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		_, err := e.pool.Exec(ctx, "UPDATE organization SET name = name WHERE id = $1", b)
		cancel()
		require.NoError(t, err, "an organization write must not wait for retention")
	}
	require.NoError(t, writer.Rollback(t.Context()))
	wait(t, done)
	assert.False(t, e.exists(t, "audit_event_202001"))
}
