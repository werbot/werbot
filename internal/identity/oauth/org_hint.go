package oauth

import (
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// maxOrgHint is how many bytes of werbot_org are kept (org_hint CHECK).
const maxOrgHint = 128

// errOrgMismatch does not repeat the hint: it is the text of an
// unauthenticated request.
var errOrgMismatch = fmt.Errorf("organization mismatch: %w", apperr.ErrFailedPrecondition)

// matchOrgHint: a sign-in that names an organization (its id, or its name in
// any case) is approved only by a caller acting in it. A hint that is an id,
// in any spelling uuid.Parse takes, matches only the id, never a name: an
// organization may be called like the id of another one.
func matchOrgHint(hint string, orgID uuid.UUID, orgName string) error {
	if hint == "" {
		return nil
	}
	ok := strings.EqualFold(hint, orgName)
	if id, err := uuid.Parse(hint); err == nil {
		ok = id == orgID
	}
	if !ok {
		return errOrgMismatch
	}
	return nil
}
