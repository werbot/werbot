package orglife

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPurgeWholeOrganization: one run takes everything of A: every row, both places of the
// bucket, the jobs, the key and the accounts of its members, a disabled one too. Everything else is as it
// was, row by row and object by object, and the journal of the installation has the
// numbers.
func TestPurgeWholeOrganization(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE user_id = $1", r.a.Member)
	ofA, others := r.rig.named(t, r.a.ID), r.others(t)
	require.Greater(t, len(ofA), 60, "control")
	require.Equal(t, 6, r.ofA(), "control")
	require.Equal(t, 1, r.jobs(t, r.a), "control")

	require.False(t, r.run(t))
	r.requirePurged(t)
	assert.Equal(t, others, r.others(t))
	assert.ElementsMatch(t, []uuid.UUID{r.a.Owner, r.a.Admin, r.a.Member}, r.named)
	assert.Zero(t, one[int](t, r.rig, "SELECT count(*) FROM users WHERE id = ANY($1)", r.named))

	data := r.purged(t)
	assert.Equal(t, []any{r.a.ID.String(), r.a.Name, 6.0, 0.0, 3.0, []any{}, []any{}},
		[]any{data["org_id"], data["name"], data["objects"], data["objects_locked"], data["accounts"], data["hooks_failed"], data["left"]})
	assert.Equal(t, true, data["modules_left_complete"])
	rows := 0 // but for the key and what goes with the organization
	for table, n := range ofA {
		partition := strings.HasPrefix(table, "audit_event_") || strings.HasPrefix(table, "query_event_")
		if !partition && !slices.Contains([]string{"organization", "membership", "user_ssh_key", "org_key"}, table) {
			rows += n
		}
	}
	assert.Equal(t, float64(rows), data["rows"])
	require.False(t, r.run(t), "the next run finds nothing")
	r.requirePurged(t)
}
