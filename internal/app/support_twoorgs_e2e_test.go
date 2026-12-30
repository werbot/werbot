package app

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

func startSupportRPC(t *testing.T) *supportRPC {
	t.Helper()
	return newSupportRPC(t, startSupportServer(t))
}

// askAdmin is askFor with the role admin.
func askAdmin(org uuid.UUID) string {
	return strings.Replace(askFor(org), "ROLE_MEMBER", "ROLE_ADMIN", 1)
}

// into is the browser of sam in org after a switch from the own organization.
func (s *supportRPC) into(t *testing.T, org uuid.UUID) *http.Client {
	t.Helper()
	at := *s.supportServer
	at.customer, at.staff = dbtest.Tenant{ID: org}, s.sam
	hc, answer := at.enter(t, s.home)
	require.NotNil(t, hc, answer)
	return hc
}

// TestE2ESupportSecondOrganization: sam has an access to the customer and asks B for
// one. Neither learns of the other, by its journal, its page and the session of sam in
// it, and an owner decides about the own request only. The end of the access to the
// customer leaves that to B as it was.
func TestE2ESupportSecondOrganization(t *testing.T) {
	s := startSupportRPC(t)
	a, b := s.customer, s.other
	ownerB, untouched := s.fresh(t, b.ID, b.Owner), s.untouched(t, s.home)
	request := func(org uuid.UUID) (id uuid.UUID) {
		t.Helper()
		s.ok(t, s.samHome, requestAccess, askAdmin(org))
		require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT id FROM support_access_request WHERE org_id = $1 AND requested_by = $2 AND status = 'pending'", org, s.sam).Scan(&id))
		return id
	}
	toA := request(a.ID)
	s.ok(t, s.owner, approveSupport, byID(toA))
	inA, before := s.into(t, a.ID), s.digest(t, a.ID)
	toB := request(b.ID)
	assert.Equal(t, before, s.digest(t, a.ID), "a request to B")

	for _, procedure := range []string{approveSupport, denySupport, revokeSupport} {
		s.refused(t, s.owner, procedure, byID(toB), "support request not found")
		s.refused(t, ownerB, procedure, byID(toA), "support request not found")
	}
	_, answer := (&supportServer{lifeServer: s.lifeServer, customer: b, staff: s.sam}).enter(t, s.home)
	assert.Contains(t, answer, "404", "B has not approved")
	s.ok(t, ownerB, approveSupport, byID(toB))
	inB := s.into(t, b.ID)

	// apart: what one side shows to an owner and to sam has nothing of the other
	apart := func(owner, sam *http.Client, own, foreign dbtest.Tenant, mine, others uuid.UUID) {
		t.Helper()
		for _, hc := range []*http.Client{owner, sam} {
			for _, got := range []string{s.ok(t, hc, whoAmI, "{}"), s.ok(t, hc, listSupport, "{}"), s.ok(t, hc, getSupport, byID(mine)),
				s.ok(t, hc, listEvents, `{"pageSize": 200}`), s.ok(t, hc, readSessions, "{}"), s.ok(t, hc, "/werbot.v1.MemberService/ListMembers", "{}")} {
				for _, secret := range []string{foreign.ID.String(), foreign.Name, others.String(), foreign.Owner.String()} {
					assert.NotContains(t, got, secret)
				}
			}
			lines, _ := s.banner(t, hc)
			assert.True(t, slices.ContainsFunc(lines, func(l bannerLine) bool { return l.RequestID == mine.String() }))
		}
		s.refused(t, owner, getSupport, byID(others), "support request not found")
		assert.Zero(t, countRows(t, s.sys, "SELECT count(*) FROM audit_event e WHERE org_id = $1 AND (e::text LIKE '%' || $2::text || '%' OR e::text LIKE '%' || $3::text || '%')",
			own.ID, foreign.ID.String(), others.String()), "the journal")
	}
	apart(s.owner, inA, a, b, toA, toB)
	apart(ownerB, inB, b, a, toB, toA)

	before = s.digest(t, b.ID)
	s.ok(t, inA, endSupport, byID(toA))
	assert.Equal(t, before, s.digest(t, b.ID), "the end in A")
	s.refused(t, inA, whoAmI, "{}", "unauthenticated")
	s.ok(t, inB, readSessions, "{}")
	assert.Equal(t, []string{"ended", "active"}, []string{s.status(t, toA), s.status(t, toB)})
	lines, _ := s.banner(t, ownerB)
	assert.Len(t, lines, 1)
	s.ok(t, inB, endSupport, byID(toB))
	assert.Equal(t, "ended", s.status(t, toB))
	untouched()
}
