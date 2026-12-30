package app

import (
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestVersionNoticeFanoutActiveOrgs: only an active organization with an outdated
// gateway gets the letter, one that is suspended or to be deleted does not, and
// they take no place in a page from those after them.
func TestVersionNoticeFanoutActiveOrgs(t *testing.T) {
	serverVersion(t, "1.5.0")
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	var active []uuid.UUID
	for _, state := range []string{"suspended", "pending_deletion", "active", "suspended", "active"} {
		org := dbtest.Org(t, pool)
		seenInstance(t, pool, org, "1.3.0", "1 hour")
		if state == "active" {
			active = append(active, org)
		}
		_, err := sys.Exec(t.Context(), "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() END WHERE id = $1", org, state)
		require.NoError(t, err)
	}
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{}) // insert only
	require.NoError(t, err)
	require.NoError(t, fanOut(t.Context(), pool, client, 1))
	assert.ElementsMatch(t, active, noticeOrgs(t, sys))
}
