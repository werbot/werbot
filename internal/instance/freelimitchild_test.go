package instance_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

// ownsChild makes user the owner of a new Free child of parent.
func (s stand) ownsChild(t *testing.T, parent, user uuid.UUID) uuid.UUID {
	t.Helper()
	child := s.NewChildOrg(t, parent, "child")
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner')", child.ID, user)
	s.setState(t, child.ID, sdk.PlanFree)
	return child.ID
}

// TestFreeOrgLimitChildren: the children of a managed service provider take none of the
// 3 places of their owner, neither at a creation nor at a restore, and the limit stops
// the restore of no child; organizations of one's own count as before.
func TestFreeOrgLimitChildren(t *testing.T) {
	s := newCloud(t)
	parent, b := s.NewOrg(t, "parent"), s.NewOrg(t, "b")
	foreign := s.NewChildOrg(t, b.ID, "foreign")
	before := []map[string]int{s.rows(t, b.ID), s.rows(t, foreign.ID)}
	a, hc, owned := s.ownsFree(t, "a", 2)
	var children []uuid.UUID
	for range 4 {
		children = append(children, s.ownsChild(t, parent.ID, a.Member))
	}
	s.deleted(t, owned[0], a.Member)
	require.NoError(t, s.restore(t, owned[0], a.Member), "beside 4 children")
	s.setState(t, s.made(t, hc, "Third"), sdk.PlanFree)
	s.refused(t, hc)

	s.deleted(t, children[0], a.Member)
	require.NoError(t, s.restore(t, children[0], a.Member), "a child, with 3 others")
	s.deleted(t, owned[0], a.Member)
	s.setState(t, s.made(t, hc, "Another third"), sdk.PlanFree)
	s.notRestored(t, owned[0], a.Member)
	assert.Equal(t, before, []map[string]int{s.rows(t, b.ID), s.rows(t, foreign.ID)}, "rows of B and its child")
}
