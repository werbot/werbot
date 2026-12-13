package access

import (
	"context"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// View returns approval id of the organization of the principal of ctx as
// Get does, and whether the principal may decide it; an approval the
// principal does not see (GetRequest) is sdk.ErrNotFound.
func (x sdkApprovals) View(ctx context.Context, approvalID uuid.UUID) (sdk.Approval, bool, error) {
	p, ok := principal.From(ctx)
	if !ok {
		return sdk.Approval{}, false, sdkErr(errApprovalNotFound)
	}
	v, err := x.s.GetRequest(ctx, p, approvalID)
	if err != nil {
		return sdk.Approval{}, false, sdkErr(err)
	}
	a, err := x.Get(ctx, approvalID)
	return a, v.CanDecide, err
}
