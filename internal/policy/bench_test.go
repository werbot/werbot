package policy

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// BenchmarkAuthorizeBindings decides one request against a snapshot whose
// bindings mostly name other users: the principal index skips them.
func BenchmarkAuthorizeBindings(b *testing.B) {
	for _, n := range []int{1, 20000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			s := snap()
			for range n - 1 {
				s.Bindings = append(s.Bindings, SnapshotBinding{ID: uuid.New(), SubjectType: "user", SubjectID: uuid.New(), ResourceIDs: []uuid.UUID{resID}})
			}
			ps, _, err := Compile(s)
			require.NoError(b, err)
			r := req("10.1.2.3", "DE", "")
			r.TeamIDs = []uuid.UUID{teamID}
			require.True(b, ps.Authorize(r).Allow)
			for b.Loop() {
				ps.Authorize(r)
			}
		})
	}
}

// BenchmarkCompile compiles 1000 bindings, every second one to a team, and 20 custom
// permits, without support and with two people of support.
func BenchmarkCompile(b *testing.B) {
	for name, support := range map[string][]uuid.UUID{"plain": nil, "support": {userID, otherID}} {
		b.Run(name, func(b *testing.B) {
			s := snap()
			s.SupportUsers = support
			for i := range 999 {
				kind := []string{"user", "team"}[i%2]
				s.Bindings = append(s.Bindings, SnapshotBinding{ID: uuid.New(), SubjectType: kind, SubjectID: uuid.New(), ResourceIDs: []uuid.UUID{resID}})
			}
			for range 20 {
				s.CustomPolicies = append(s.CustomPolicies, SnapshotCustomPolicy{ID: uuid.New(), Cedar: "permit (principal, action, resource) when { context.port == 1 };"})
			}
			for b.Loop() {
				_, _, err := Compile(s)
				require.NoError(b, err)
			}
		})
	}
}
