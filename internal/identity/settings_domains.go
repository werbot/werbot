package identity

import (
	"fmt"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/domainname"
)

const maxClientDomains = 100 // entries of mcp_allowed_client_domains

// validateClientDomains: at most 100 distinct domains, each a lower-case
// DNS name of at most 253 bytes with two or more labels.
func validateClientDomains(domains []string) error {
	if len(domains) > maxClientDomains {
		return fmt.Errorf("mcp_allowed_client_domains lists more than 100 domains: %w", apperr.ErrInvalidArgument)
	}
	seen := make(map[string]bool, len(domains))
	for _, d := range domains {
		if seen[d] {
			return fmt.Errorf("mcp_allowed_client_domains lists %q twice: %w", d, apperr.ErrInvalidArgument)
		}
		if !domainname.Valid(d) {
			return fmt.Errorf("mcp_allowed_client_domains: %q is not a lower-case domain name: %w", d, apperr.ErrInvalidArgument)
		}
		seen[d] = true
	}
	return nil
}
