package instance

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/instance/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// FreeOrgsPerOwner is how many Free organizations one person can own in a
// cloud before they create or restore no more.
const FreeOrgsPerOwner = 3

var errFreeOrgLimit = fmt.Errorf("free organization limit reached: move an organization to a paid plan or delete one: %w",
	apperr.ErrFailedPrecondition)

// unchecked is the check of a creation that no limit applies to.
func unchecked(pgx.Tx) error { return nil }

// free asks the plan of org, which can take 2 s.
func (s *Service) free(ctx context.Context, org uuid.UUID) (bool, error) {
	free := s.Limits.For(ctx, org).Free()
	return free, ctx.Err() // no plan was read
}

// freeLimit returns the check of FreeOrgsPerOwner for the transaction in which
// user gets one more Free organization. The plans are asked here, before it.
// Outside a cloud the check passes everybody.
func (s *Service) freeLimit(ctx context.Context, user uuid.UUID) (func(pgx.Tx) error, error) {
	if !s.Limits.Cloud() {
		return unchecked, nil
	}
	var owned []uuid.UUID
	err := s.system(ctx, func(_ pgx.Tx, q *dbq.Queries) (err error) {
		owned, err = q.OwnedOrganizations(ctx, user)
		return err
	})
	if err != nil {
		return nil, err
	}
	paid := map[uuid.UUID]bool{}
	// ponytail: one plan at a time; ask at once if owners of many organizations wait too long
	for _, id := range owned {
		free, err := s.free(ctx, id)
		if err != nil {
			return nil, err
		}
		paid[id] = !free
	}
	return func(tx pgx.Tx) error {
		q := dbq.New(tx)
		// Creations and restores of one user take turns: each counts what the one before made.
		if err := q.LockUser(ctx, user); err != nil {
			return err
		}
		owned, err := q.OwnedOrganizations(ctx, user)
		if err != nil {
			return err
		}
		free := 0
		for _, id := range owned {
			if !paid[id] { // one that appeared since the plans were asked too
				free++
			}
		}
		if free >= FreeOrgsPerOwner {
			return errFreeOrgLimit
		}
		return nil
	}, nil
}

// RestoreLimit is the limit at the restore of org by its owner user
// (orglife.Lifecycle.RestoreLimit): freeLimit, as at a creation, when org is on
// Free. Its check is nil when no limit applies. Instance admins have none, as
// long as they are one, and a child of another organization is not counted.
func (s *Service) RestoreLimit(ctx context.Context, user, org uuid.UUID) (func(pgx.Tx) error, error) {
	if !s.Limits.Cloud() {
		return nil, nil
	}
	if principal.RequireInstanceAdmin(ctx) == nil {
		return func(tx pgx.Tx) error { return orgstate.RequireAdmin(ctx, tx, user) }, nil
	}
	var child bool
	if err := s.system(ctx, func(tx pgx.Tx, _ *dbq.Queries) (err error) {
		child, err = IsChild(ctx, tx, org)
		return err
	}); err != nil || child {
		return nil, err
	}
	if free, err := s.free(ctx, org); err != nil || !free {
		return nil, err
	}
	return s.freeLimit(ctx, user)
}
