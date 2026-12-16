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
