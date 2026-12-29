package modules

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/supportaccess"
)

// errBoundEntry refuses a session bound to its organization (Principal.IdPBound): it
// cannot switch to the child, so the access would be of no use.
var errBoundEntry = fmt.Errorf("this session is bound to the identity provider of your organization: have the organization verify "+
	"the domain of your email and sign in again, or sign in with a password and a second factor if the organization allows it: %w", apperr.ErrFailedPrecondition)

// Enter leaves the rest to EnterMSP, which counts, locks, checks the child and the role
// once more and writes the events of all journals.
func (o hostOrgs) Enter(ctx context.Context, childID uuid.UUID, reason string, d time.Duration) (requestID uuid.UUID, active bool, err error) {
	p, err := parentAdmin(ctx)
	if err == nil && p.IdPBound {
		err = errBoundEntry
	}
	if err != nil {
		return uuid.Nil, false, apperr.ToConnect(err)
	}
	r, err := o.cfg.Support.EnterMSP(ctx, supportaccess.MSPEntry{OrgID: childID, ParentID: p.OrgID, UserID: p.UserID, Reason: reason, Duration: d})
	if err != nil {
		return uuid.Nil, false, apperr.Busy(err)
	}
	return r.ID, r.StartedAt != nil, nil
}
