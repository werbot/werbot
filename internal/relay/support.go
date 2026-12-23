package relay

import (
	"context"
	"time"

	"github.com/werbot/werbot/internal/platform/principal"
)

// accessCheck is how often the support access of a viewer is read again, and the limit
// of one read: a revoke ends the view within two of them, also without an answer.
const accessCheck = time.Second

// checkAccess reads the support access of the viewer p, which is known to last for
// left: what is left of it now, 0 when it is over or cannot be read, and the reason to
// close the view with after that.
func (r *Relay) checkAccess(ctx context.Context, p principal.Principal, left time.Duration) (time.Duration, string) {
	rctx, cancel := context.WithTimeout(ctx, min(left, accessCheck))
	defer cancel()
	read, err := r.tickets.SupportLeft(rctx, p)
	switch {
	case err == nil:
		return read, ReasonSupportEnded
	case left < accessCheck && rctx.Err() != nil: // it ended during the read
		return 0, ReasonSupportEnded
	case ctx.Err() == nil:
		r.log.WarnContext(ctx, "relay: support access of a viewer not read", "error", err)
	}
	return 0, ReasonError
}

// endWithAccess closes pipe, a view of p of somebody's session, when the support access
// of p, which has left to go, ends by its time or by a revoke, or cannot be read. It
// returns when the view is over (ctx). It does not need the gateway, so that it holds
// with an older one too.
// ponytail: one read a second for each view of support, which are few; wake it by
// werbot_org_changed if they become many.
func (r *Relay) endWithAccess(ctx context.Context, p principal.Principal, pipe Pipe, left time.Duration) {
	reason := ReasonSupportEnded
	for left > 0 {
		wait := min(left, accessCheck)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if left -= wait; left > 0 {
			left, reason = r.checkAccess(ctx, p, left)
		}
	}
	if ctx.Err() == nil {
		_ = pipe.Close(reason)
	}
}
