package credential

import (
	"cmp"
	"fmt"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

// vaultKind is the core kind; a store input without a kind is a vault store.
const vaultKind = "vault"

// Refusals of store kinds, auth methods, ref schemes and licenses.
var (
	ErrUnknownKind       = fmt.Errorf("unknown secret store kind: %w", apperr.ErrInvalidArgument)
	ErrUnknownAuthMethod = fmt.Errorf("unknown auth method: %w", apperr.ErrInvalidArgument)
	ErrSchemeMismatch    = fmt.Errorf("reference scheme does not match store kind: %w", apperr.ErrInvalidArgument)
	ErrNotLicensed       = fmt.Errorf("feature not licensed: %w", apperr.ErrPermissionDenied)
	ErrLicenseExpired    = fmt.Errorf("license expired: %w", apperr.ErrFailedPrecondition)
	ErrSecretNeeded      = fmt.Errorf("changing the store settings needs the auth secret again: %w", apperr.ErrInvalidArgument)
)

// describe returns the rules of kind: a kind missing from this binary or
// registered without secrets.Describer is unknown.
func describe(kind string) (secrets.Describer, error) {
	p, _ := secrets.Lookup(kind)
	if d, ok := p.(secrets.Describer); ok {
		return d, nil
	}
	return nil, ErrUnknownKind
}

// grant is the grant of d's feature; a core kind (feature "") is fully
// granted, a nil License grants nothing.
func (s *Service) grant(d secrets.Describer) sdk.Grant {
	f := d.Feature()
	if f == "" {
		return sdk.Grant{Enforce: true, Configure: true}
	}
	if s.License == nil {
		return sdk.Grant{}
	}
	return s.License(f)
}

// licensed refuses a change to a store of d's kind without a grant of its
// feature (ErrNotLicensed) or with an expired one (ErrLicenseExpired). Reads
// and deletes never ask.
func (s *Service) licensed(d secrets.Describer) error {
	g := s.grant(d)
	switch {
	case !g.Enforce:
		return ErrNotLicensed
	case !g.Configure:
		return ErrLicenseExpired
	}
	return nil
}

// enforced refuses the use of a store of d's kind without a grant of its
// feature (ErrNotLicensed); an expired grant keeps working (C17).
func (s *Service) enforced(d secrets.Describer) error {
	if !s.grant(d).Enforce {
		return ErrNotLicensed
	}
	return nil
}

// refScheme is the scheme of r: a vault reference has Scheme "".
func refScheme(r secrets.Ref) string { return cmp.Or(r.Scheme, vaultKind) }
