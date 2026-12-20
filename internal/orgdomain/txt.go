package orgdomain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// The proof of a domain: the TXT record TXTPrefix + token of the name
// ChallengePrefix + domain.
const (
	ChallengePrefix = "_werbot-challenge."
	TXTPrefix       = "werbot-verify="
)

// LookupTXT returns the TXT records of name, as net.Resolver.LookupTXT does.
type LookupTXT func(ctx context.Context, name string) ([]string, error)

// tokenPattern: 32 bytes in base64url without padding.
var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// ParseTXT returns the token of a challenge record; ok is false for any
// other record.
func ParseTXT(record string) (token string, ok bool) {
	token, ok = strings.CutPrefix(strings.TrimSpace(record), TXTPrefix)
	if !ok || !tokenPattern.MatchString(token) {
		return "", false
	}
	return token, true
}

// checkTXT looks the challenge of d up: nil when one of the records carries
// its token, apperr.ErrFailedPrecondition when none does, and
// apperr.ErrUnavailable when DNS gave no answer.
func (s *Service) checkTXT(ctx context.Context, d Domain) error {
	ctx, cancel := context.WithTimeout(ctx, LookupTimeout)
	defer cancel()
	name := ChallengePrefix + d.Domain
	// The final dot makes the name absolute: without it the resolver also
	// tries the search domains of the host, and a record there proves nothing.
	records, err := s.lookup(ctx, name+".")
	if dnsErr, ok := errors.AsType[*net.DNSError](err); err != nil && (!ok || !dnsErr.IsNotFound) {
		slog.WarnContext(ctx, "domain challenge lookup failed", "name", name, "err", err)
		return fmt.Errorf("dns lookup failed: %w", apperr.ErrUnavailable)
	}
	if !slices.ContainsFunc(records, func(r string) bool {
		token, ok := ParseTXT(r)
		return ok && token == d.Token
	}) {
		return fmt.Errorf("TXT record not found: %s: %w", name, apperr.ErrFailedPrecondition)
	}
	return nil
}
