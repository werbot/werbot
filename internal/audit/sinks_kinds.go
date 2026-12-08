package audit

import (
	"fmt"

	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// ListSinkKinds returns every registered sink kind by kind, whatever the
// license grants (the web hides the unlicensed ones).
func (s *Sinks) ListSinkKinds() []sdk.AuditSinkKind { return s.kinds.List() }

// method is what a sink API call does to a sink, for its kind checks.
type method int

const (
	change method = iota // Create, Update, Reset
	probe                // Test
	remove               // Delete
)

var (
	errNotLicensed = fmt.Errorf("%w: %w", export.ErrNotLicensed, apperr.ErrPermissionDenied)
	errExpired     = fmt.Errorf("license expired: %w", apperr.ErrFailedPrecondition)
)

// kindFor is the registered kind named name for m (C15, C16). A sink of a
// kind outside the registry (its module is gone) can only be deleted. A
// module kind whose feature is not granted allows only Delete; with an
// expired license (Enforce without Configure) everything but Test.
func (s *Sinks) kindFor(name string, m method) (sdk.AuditSinkKind, error) {
	k, ok := s.kinds.Lookup(name)
	g := sdk.Grant{Enforce: true, Configure: true} // core kinds, and an unknown kind has no feature
	if ok && k.Feature != "" {
		g = s.grant(k.Feature)
	}
	switch {
	case !ok && m != remove:
		return k, fmt.Errorf("%w: %w", export.ErrUnknownKind, apperr.ErrInvalidArgument)
	case !g.Enforce && m != remove:
		return k, errNotLicensed
	case g.Enforce && !g.Configure && m != probe:
		return k, errExpired
	}
	return k, nil
}

func (s *Sinks) grant(f sdk.Feature) sdk.Grant {
	if s.license == nil {
		return sdk.Grant{}
	}
	return s.license(f)
}
