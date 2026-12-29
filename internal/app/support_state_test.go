package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestSupportOutsideStateGate: a person whose own organization is suspended asks for
// access and ends it, with an event in both journals. While that organization is being
// deleted the person ends an access but gets no new one. The owner of a suspended customer
// decides.
func TestSupportOutsideStateGate(t *testing.T) {
	s := startSupportRPC(t)
	state := func(org uuid.UUID, state string) {
		s.exec(t, `UPDATE organization SET state = $2, purge_after = CASE WHEN $2 = 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1`, org, state)
	}
	for _, home := range []string{"suspended", "pending_deletion"} {
		state(s.home, home)
		_, got := s.ask(t, s.samHome, "/werbot.v1.TeamService/CreateTeam", `{"name": "x"}`)
		assert.Contains(t, got, "organization "+strings.ReplaceAll(home, "_", " "), "control")
		var id uuid.UUID
		if home == "suspended" {
			s.ok(t, s.samHome, requestAccess, askFor(s.customer.ID))
			id = s.open(t)
			assert.Equal(t, [2]int{1, 1}, s.told(t, id, "request"), home)
		} else {
			_, got = s.ask(t, s.samHome, requestAccess, askFor(s.customer.ID))
			assert.Contains(t, got, "requester needs an enabled membership in an organization of their own that is neither blocked nor being deleted")
			id = s.waiting(t)
		}
		dbtest.GrantSupport(t, s.pool, id)
		s.ok(t, s.samHome, endSupport, byID(id))
		assert.Equal(t, [2]int{1, 1}, s.told(t, id, "end"), home)
	}
	state(s.home, "active")
	state(s.customer.ID, "suspended")
	s.ok(t, s.samHome, requestAccess, askFor(s.customer.ID))
	id := s.open(t)
	s.ok(t, s.owner, approveSupport, byID(id))
	lines, _ := s.banner(t, s.owner)
	assert.True(t, slices.ContainsFunc(lines, func(l bannerLine) bool { return l.RequestID == id.String() }), "the banner of a suspended customer")
	s.ok(t, s.owner, revokeSupport, byID(id))
	s.ok(t, s.owner, denySupport, byID(s.waiting(t)))
	id = s.active(t)
	s.ok(t, clientIn(t, s.sys, s.customer.ID, s.sam), endSupport, byID(id))
	assert.Equal(t, "ended", s.status(t, id))
}
