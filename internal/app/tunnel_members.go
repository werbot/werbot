package app

import (
	"slices"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/identity"
)

// snapshotMembers are ms for the snapshot, in their order: by user id, with
// sorted teams.
func snapshotMembers(ms []identity.OrgMember) []*gatewayv1.Member {
	var out []*gatewayv1.Member
	for _, m := range ms {
		pm := &gatewayv1.Member{UserId: m.UserID.String(), TeamIds: make([]string, len(m.TeamIDs))}
		for i, id := range m.TeamIDs {
			pm.TeamIds[i] = id.String()
		}
		out = append(out, pm)
	}
	return out
}

// userIDs are the users of ms.
func userIDs(ms []identity.OrgMember) []uuid.UUID {
	out := make([]uuid.UUID, len(ms))
	for i, m := range ms {
		out[i] = m.UserID
	}
	return out
}

// supportUsers are the people whom the policy of a snapshot with the members ms leaves out
// as support: those of listed, which was read with the rules, and those who are support in
// ms. The two reads are apart, and an access may end and the next one start in between:
// whoever is support in either read is left out, whichever read is first. Who becomes
// support only after both is not known here; the start of a session decides about them.
func supportUsers(ms []identity.OrgMember, listed []uuid.UUID) []uuid.UUID {
	for _, m := range ms {
		if m.Support && !slices.Contains(listed, m.UserID) {
			listed = append(listed, m.UserID)
		}
	}
	return listed
}
