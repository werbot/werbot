package app

import (
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// TestCheckAccessMemberLeaves: the server decides like a gateway about somebody who is
// removed while it reads the policy, although nobody tells it the members: the binding or
// the grant that it has read already gives nothing.
func TestCheckAccessMemberLeaves(t *testing.T) {
	for _, by := range []string{"binding", "grant"} {
		t.Run(by, func(t *testing.T) {
			s := newSupportPolicy(t)
			s.exec(t, "DELETE FROM custom_policy WHERE org_id = $1", s.f.OrgID) // the permit for everybody
			user := s.f.OtherMemberID
			if by == "binding" {
				s.bind(s.owner, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: user.String(), ResourceId: s.f.ResourceID.String()})
			} else {
				s.f.Grant(t, s.pool, user, s.f.ResourceID, time.Hour)
			}
			allows := func(user uuid.UUID) bool {
				d, err := s.d.Policy.CheckAccess(s.owner, s.f.OrgID, user, s.f.ResourceID, netip.MustParseAddr("10.1.2.3"), time.Time{}, 22)
				assert.NoError(t, err)
				return d.Allow
			}
			require.True(t, allows(user), "control")

			gate := s.gate(t, "lock") // read after the bindings and the grants
			decided := make(chan bool, 1)
			go func() { decided <- allows(user) }()
			gate.reached(t)
			s.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.f.OrgID, user)
			gate.open(t)
			assert.False(t, <-decided)
			assert.True(t, allows(s.f.MemberID), "a member of the team")
		})
	}
}
