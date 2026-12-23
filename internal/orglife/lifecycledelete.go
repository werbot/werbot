package orglife

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

const (
	// PendingDeletion is how long a deleted organization can come back at least.
	PendingDeletion = 30 * 24 * time.Hour
	// holdsWait bounds one look at the legal holds, the wait for a connection
	// included. The second one is made with the organization locked.
	holdsWait = 5 * time.Second
)

var (
	errConfirmName = fmt.Errorf("type the organization name to confirm: %w", apperr.ErrInvalidArgument)
	errHeld        = fmt.Errorf("organization has an active legal hold: %w", apperr.ErrFailedPrecondition)
	errSigningKey  = fmt.Errorf("organization holds the installation signing key; rotate it to built-in keys first: %w", apperr.ErrFailedPrecondition)
	errLastOfAdmin = fmt.Errorf("the last organization of an instance admin cannot be deleted: %w", apperr.ErrFailedPrecondition)
	// The cause of these two is for the operator: it goes to the log.
	errHoldsUnread     = fmt.Errorf("the legal holds cannot be read, try again later: %w", apperr.ErrUnavailable)
	errRetentionUnread = fmt.Errorf("the retention of the recordings cannot be read, try again later: %w", apperr.ErrUnavailable)
)

// Delete marks the active organization of its owner p for deletion, when
// confirmName is its exact name, and returns when its data goes at the earliest.
func (l *Lifecycle) Delete(ctx context.Context, p principal.Principal, confirmName string) (time.Time, error) {
	return l.delete(ctx, p, p.OrgID, func(o lockedOrg) error {
		if err := orgstate.Check(o.state, o.purging); err != nil {
			return err
		}
		if confirmName != o.name {
			return errConfirmName
		}
		return nil
	}, func(tx pgx.Tx, _ lockedOrg, purgeAfter *time.Time) error {
		return changedByOwner(ctx, tx, p, "delete", map[string]any{"purge_after": purgeAfter})
	})
}

// DeleteByAdmin is Delete for the active or suspended organization orgID, which
// its owner cannot restore then.
func (l *Lifecycle) DeleteByAdmin(ctx context.Context, admin principal.Principal, orgID uuid.UUID) (time.Time, error) {
	return l.delete(ctx, admin, orgID, func(o lockedOrg) error {
		if o.state == orgstate.Suspended {
			return nil
		}
		return orgstate.Check(o.state, o.purging)
	}, func(tx pgx.Tx, o lockedOrg, purgeAfter *time.Time) error {
		return changedByAdmin(ctx, tx, admin, o, "delete", purgeAfter)
	})
}

// delete marks orgID for deletion by p. allowed says whether its state permits
// it, changed audits it. What must not wait with the organization locked is asked
// before the transaction.
func (l *Lifecycle) delete(ctx context.Context, p principal.Principal, orgID uuid.UUID, allowed func(lockedOrg) error,
	changed func(pgx.Tx, lockedOrg, *time.Time) error) (purgeAfter time.Time, err error) {
	if err := l.notHeld(ctx, orgID); err != nil {
		return time.Time{}, err
	}
	byDefault, err := l.stores.installRetention(ctx)
	if err != nil {
		l.logger.ErrorContext(ctx, "delete organization: the retention of the recording storage cannot be read", "org_id", orgID, "err", err)
		return time.Time{}, errRetentionUnread
	}
	select {
	case l.deleting <- struct{}{}:
		defer func() { <-l.deleting }()
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	}
	err = l.system(ctx, func(tx pgx.Tx) error {
		o, err := l.lockDeletable(ctx, tx, orgID, allowed)
		if err != nil {
			return err
		}
		if purgeAfter, err = markDeleted(ctx, tx, p, orgID, byDefault); err != nil {
			return err
		}
		if err := l.signOut(ctx, tx, orgID); err != nil {
			return fmt.Errorf("orglife: sign out: %w", err)
		}
		return changed(tx, o, &purgeAfter)
	})
	if err != nil {
		return time.Time{}, err
	}
	return purgeAfter, nil
}

// lockDeletable locks the installation and orgID, which may be deleted. The legal
// holds are asked once more, last: one that was set since the first look counts.
func (l *Lifecycle) lockDeletable(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, allowed func(lockedOrg) error) (lockedOrg, error) {
	if err := lockInstallation(ctx, tx); err != nil {
		return lockedOrg{}, err
	}
	o, err := lockOrg(ctx, tx, orgID)
	if err != nil {
		return o, err
	}
	if err := allowed(o); err != nil {
		return o, err
	}
	if err := deletable(ctx, tx, orgID); err != nil {
		return o, err
	}
	return o, l.notHeld(ctx, orgID)
}

// lockInstallation makes one deletion wait for the other, so two of them never
// leave an instance admin without an organization (deletable).
func lockInstallation(ctx context.Context, tx pgx.Tx) error {
	tag, err := tx.Exec(ctx, "SELECT FROM installation FOR UPDATE")
	if err == nil && tag.RowsAffected() != 1 {
		err = errors.New("no row")
	}
	if err != nil {
		return fmt.Errorf("orglife: lock installation: %w", err)
	}
	return nil
}

// deletable refuses the organization whose key store signs for the installation,
// and one without which no instance admin could sign in: they need an enabled
// membership in an organization that is not deleted.
func deletable(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	var signs, others bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM oauth_signing_key WHERE org_id = $1),
		EXISTS (SELECT 1 FROM membership m JOIN users u ON u.id = m.user_id JOIN organization o ON o.id = m.org_id
			WHERE u.instance_admin AND m.disabled_at IS NULL AND o.id <> $1 AND o.state <> 'pending_deletion')`, orgID).Scan(&signs, &others)
	switch {
	case err != nil:
		return fmt.Errorf("orglife: look for what forbids the deletion: %w", err)
	case signs:
		return errSigningKey
	case !others:
		return errLastOfAdmin
	}
	return nil
}

// markDeleted sets the state and returns the date of the purge: PendingDeletion
// from now, or later when a recording is kept longer.
func markDeleted(ctx context.Context, tx pgx.Tx, p principal.Principal, orgID uuid.UUID, byDefault time.Duration) (purgeAfter time.Time, err error) {
	kept, err := keptUntil(ctx, tx, orgID, byDefault)
	if err != nil {
		return time.Time{}, err
	}
	if err := tx.QueryRow(ctx, `UPDATE organization SET state = $2, deleted_by = $3, purge_after = greatest(now() + $4::interval, $5)
		WHERE id = $1 RETURNING purge_after`, orgID, orgstate.PendingDeletion, p.UserID, PendingDeletion, kept).Scan(&purgeAfter); err != nil {
		return time.Time{}, fmt.Errorf("orglife: mark deleted: %w", err)
	}
	return purgeAfter.UTC(), nil
}

// keptUntil is when the storage of the installation lets the last recording of
// orgID go; nil without one there. byDefault is installRetention: the bucket keeps
// each object that long, also of a recording without retain_until. One that is not
// finished can still get objects. Own buckets do not count: a purge leaves them alone.
func keptUntil(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, byDefault time.Duration) (until *time.Time, err error) {
	if err := tx.QueryRow(ctx, `SELECT greatest(max(retain_until), max(coalesce(verified_at, now())) + $2::interval)
		FROM recording WHERE org_id = $1 AND store NOT LIKE 'org:%'`, orgID, byDefault).Scan(&until); err != nil {
		return nil, fmt.Errorf("orglife: retention of the recordings: %w", err)
	}
	return until, nil
}

// installRetention is how long the bucket of the installation locks each object
// that is written to it; 0 without such a default or without object lock.
func (s *Stores) installRetention(ctx context.Context) (time.Duration, error) {
	b, ok := s.install.(interface {
		LockConfig(ctx context.Context) (recordings.LockConfig, error)
	})
	if !ok {
		return 0, nil
	}
	var lock recordings.LockConfig
	err := s.within(ctx, func(ctx context.Context) (err error) {
		lock, err = b.LockConfig(ctx)
		return err
	})
	if err != nil && !errors.Is(err, recordings.ErrLockUnsupported) {
		return 0, err
	}
	return lock.DefaultRetention, nil
}

// notHeld refuses an organization with an active legal hold, and any while the
// holds cannot be read. A window without an organization holds every one.
func (l *Lifecycle) notHeld(ctx context.Context, orgID uuid.UUID) error {
	wctx, cancel := context.WithTimeout(ctx, l.holdsWait)
	defer cancel()
	windows, err := l.holds(wctx)
	if err != nil {
		l.logger.ErrorContext(ctx, "delete organization: the legal holds cannot be read", "org_id", orgID, "err", err)
		return errHoldsUnread
	}
	for _, w := range windows {
		if w.OrgID == orgID || w.OrgID == uuid.Nil {
			return errHeld
		}
	}
	return nil
}
