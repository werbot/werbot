package policy

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/policy/dbq"
)

// loadSupport reads the people of support, whom exceptSupport names, into snap. The query
// is the one place that says who they are.
func loadSupport(ctx context.Context, st *dbq.Queries, snap *Snapshot) (err error) {
	snap.SupportUsers, err = st.SupportUsers(ctx, snap.OrgID)
	return err
}

// exceptSupport is the clause that keeps a permit from the people of support, users; ""
// when there are none. Support is let in only by who named this very person: a binding
// to the user, or a grant of a request that a person of the organization approved. Every
// other permit that reaches people has the clause: a binding to a team, a custom policy.
// Forbids have none, so they hold for support as for everybody.
func exceptSupport(users []uuid.UUID) string {
	if len(users) == 0 {
		return ""
	}
	return "\nunless { [" + strings.Join(entityRefs("Werbot::User", users), ", ") + "].contains(principal) }"
}
