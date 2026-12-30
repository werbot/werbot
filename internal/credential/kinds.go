package credential

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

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

// grants is what one organization may use of the store kinds, by feature.
type grants map[sdk.Feature]sdk.Grant

// grants asks License what orgID may use of the store kinds names;
// without names, of every kind of this binary. A core kind (feature "") is
// fully granted and asks nothing, a nil License grants nothing. Ask before a
// transaction opens: the source of plans may be slow.
func (s *Service) grants(ctx context.Context, orgID uuid.UUID, names ...string) grants {
	out := grants{"": {Enforce: true, Configure: true}}
	if s.License == nil {
		return out
	}
	for _, p := range secrets.Kinds() {
		f := p.(secrets.Describer).Feature() // Kinds returns describers only
		if f == "" || (len(names) > 0 && !slices.Contains(names, p.Kind())) {
			continue
		}
		out[f] = s.License(ctx, orgID, f)
	}
	return out
}

// licensed refuses a change to a store of d's kind without a grant of its
// feature (ErrNotLicensed) or with an expired license or a frozen plan
// (ErrLicenseExpired). Reads and deletes never ask.
func (g grants) licensed(d secrets.Describer) error {
	switch has := g[d.Feature()]; {
	case !has.Enforce:
		return ErrNotLicensed
	case !has.Configure:
		return ErrLicenseExpired
	}
	return nil
}

// enforced refuses the use of a store of d's kind without a grant of its
// feature (ErrNotLicensed); an expired grant keeps working (C17).
func (g grants) enforced(d secrets.Describer) error {
	if !g[d.Feature()].Enforce {
		return ErrNotLicensed
	}
	return nil
}

// refScheme is the scheme of r: a vault reference has Scheme "".
func refScheme(r secrets.Ref) string { return cmp.Or(r.Scheme, vaultKind) }
