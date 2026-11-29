package identity

import (
	"fmt"
	"strings"

	"github.com/werbot/werbot/internal/platform/apperr"
)

const (
	maxClientDomains = 100 // entries of mcp_allowed_client_domains
	maxDomainBytes   = 253
	maxLabelBytes    = 63
)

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
		if !validDomain(d) {
			return fmt.Errorf("mcp_allowed_client_domains: %q is not a lower-case domain name: %w", d, apperr.ErrInvalidArgument)
		}
		seen[d] = true
	}
	return nil
}

// validDomain: at most 253 bytes, at least two labels, each validLabel.
func validDomain(d string) bool {
	labels := strings.Split(d, ".")
	if len(d) > maxDomainBytes || len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !validLabel(l) {
			return false
		}
	}
	return true
}

// validLabel: 1–63 bytes of [a-z0-9-], no hyphen first or last.
func validLabel(l string) bool {
	if l == "" || len(l) > maxLabelBytes || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	return !strings.ContainsFunc(l, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
	})
}
