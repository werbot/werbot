package policy

import (
	"context"
	"net/netip"
	"time"

	"github.com/google/uuid"
)

// CheckAccessMFA is CheckAccess, now and without a port, for a user whose last
// second factor of method ("totp" | "webauthn"; "": none) is age old. It is
// for access that no gateway session follows: nothing asks for the factor
// later.
func (s *Service) CheckAccessMFA(ctx context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr, age time.Duration, method string) (Decision, error) {
	c, err := s.prepare(ctx, orgID, subject{user: userID}, resourceID, ip, time.Time{})
	if err != nil {
		return Decision{}, err
	}
	c.req.MFAAgeSeconds, c.req.MFAMethod = int64(age/time.Second), method
	return c.ps.Authorize(c.req), nil
}
