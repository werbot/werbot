// Package orgdomain keeps the email domains of an organization. The
// organization proves a domain with a DNS TXT record (ParseTXT); sign-in
// trusts only verified domains, and one organization holds a domain verified.
package orgdomain

import (
	_ "embed"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/domainname"
)

// Limits of the domains and their DNS checks.
const (
	MaxPerOrg     = 20                 // domains of one organization
	RecheckEvery  = 24 * time.Hour     // of a verified domain
	UnverifyAfter = 7 * 24 * time.Hour // since the first check that found no TXT record
	LookupTimeout = 5 * time.Second
	VerifyPerOrg  = 30 // checks (Verify) of one organization a minute
)

// Domain is an email domain of an organization; VerifiedAt is nil until its
// TXT record was found, CheckedAt is the last lookup by the job, or the Verify
// that found the record (nil: never) and MissingSince the first check of the
// row of checks that found no record or got no answer, nil while the record
// is found.
type Domain struct {
	ID                                  uuid.UUID
	Domain, Token                       string
	VerifiedAt, CheckedAt, MissingSince *time.Time
	CreatedAt                           time.Time
}

// Normalize returns the stored form of s: trimmed, lower case, without the
// root dot. It refuses a name that is not ASCII (an internationalized one
// comes in punycode), not a valid domain, too long for its challenge name or
// a public email domain. ASCII is checked first: lower case turns some other
// letters into ASCII ones.
func Normalize(s string) (string, error) {
	d := strings.TrimSpace(s)
	if strings.ContainsFunc(d, func(r rune) bool { return r > 0x7f }) {
		return "", invalid("domain must be ASCII (punycode)")
	}
	d = strings.TrimSuffix(strings.ToLower(d), ".")
	switch {
	case !domainname.Valid(d) || len(ChallengePrefix+d) > domainname.MaxBytes:
		return "", invalid("invalid domain")
	case IsPublic(d):
		return "", invalid("public email domain cannot be verified")
	}
	return d, nil
}

func invalid(text string) error { return fmt.Errorf("%s: %w", text, apperr.ErrInvalidArgument) }

//go:embed public.txt
var publicList string

// publicDomains is the set of publicList.
var publicDomains = sync.OnceValue(func() map[string]bool {
	set := map[string]bool{}
	for line := range strings.Lines(publicList) {
		if d := strings.TrimSpace(line); d != "" && !strings.HasPrefix(d, "#") {
			set[d] = true
		}
	}
	return set
})

// IsPublic reports whether domain, in stored form, is a public email domain
// (public.txt) or below one.
func IsPublic(domain string) bool {
	for ok := true; ok; _, domain, ok = strings.Cut(domain, ".") {
		if publicDomains()[domain] {
			return true
		}
	}
	return false
}
