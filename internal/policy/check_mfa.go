package policy

import (
	"context"
	"net/netip"
	"time"

	"github.com/google/uuid"
)

// CheckAccessMFA is CheckAccess, now and without a port, for a user whose last
// second factor of method ("totp" | "webauthn"; "": none) is age old and who
// calls from the CLI session cliSession (uuid.Nil: none), which a lock may name.
// It is for an answer that cannot wait for a gateway to ask for the factor.
func (s *Service) CheckAccessMFA(ctx context.Context, orgID, userID, resourceID uuid.UUID, ip netip.Addr, age time.Duration, method string, cliSession uuid.UUID) (Decision, error) {
	c, err := s.prepare(ctx, orgID, subject{user: userID}, resourceID, ip, time.Time{})
	if err != nil {
		return Decision{}, err
	}
	c.req.MFAAgeSeconds, c.req.MFAMethod = int64(age/time.Second), method
	c.req.CLISessionID = cliSession
	return c.ps.Authorize(c.req), nil
}
