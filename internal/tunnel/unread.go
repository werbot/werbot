package tunnel

import (
	"context"

	"connectrpc.com/connect"
)

// failSignIn is fail for the question who signs in: a cause that is no refusal says nothing
// about the key, certificate or ticket. The gateway lets nobody in on it, but tells the user to
// try again and reports no denial.
func (h *Handler) failSignIn(ctx context.Context, op string, err error) error {
	ce := h.fail(ctx, op, err)
	if connect.CodeOf(ce) == connect.CodeInternal {
		return unavailable("authentication unavailable")
	}
	return ce
}
