package audit

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/audit/dbq"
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
// expired license (Enforce without Configure) only Test and Delete, and
// Update only to disable the sink (disablesOnly).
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
	case g.Enforce && !g.Configure && m == change:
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

// lockUpdate is lockKind for an Update of sink in.ID of org to in: with an
// expired license only an Update that disables the sink (disablesOnly).
func (s *Sinks) lockUpdate(ctx context.Context, q *dbq.Queries, org uuid.UUID, in Sink, secret string) (dbq.GetSinkForExportRow, sdk.AuditSinkKind, error) {
	cur, k, err := s.lockKind(ctx, q, org, in.ID)
	if errors.Is(err, errExpired) && disablesOnly(ctx, q, org, cur, in, secret) {
		err = nil
	}
	return cur, k, err
}

// disablesOnly reports whether in turns off the enabled sink in.ID of org,
// stored as cur, and changes nothing else: the one Update an expired license
// allows (Ruling L-a).
func disablesOnly(ctx context.Context, q *dbq.Queries, org uuid.UUID, cur dbq.GetSinkForExportRow, in Sink, secret string) bool {
	config, err := configOf(in)
	if err != nil || !cur.Enabled || in.Enabled || secret != "" || !sameJSON(cur.Config, config) {
		return false
	}
	old, err := getSink(ctx, q, org, in.ID)
	return err == nil && old.Name == in.Name && old.Format == in.Format && slices.Equal(old.Categories, in.Categories)
}
