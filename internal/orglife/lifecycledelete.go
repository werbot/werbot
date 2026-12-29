package orglife

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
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
	errHeld        = fmt.Errorf("organization has an active legal hold: release it in the Enterprise edition first, an expired license is enough: %w", apperr.ErrFailedPrecondition)
	errSigningKey  = fmt.Errorf("organization holds the installation signing key; rotate it to built-in keys first: %w", apperr.ErrFailedPrecondition)
	errLastOfAdmin = fmt.Errorf("the last organization of an instance admin cannot be deleted: an instance admin must be able to manage the installation from another organization; "+
		"that takes an enabled membership in one that is not being deleted, and there a sign-in with a password or a verified email domain: %w", apperr.ErrFailedPrecondition)
	errHasChildren  = fmt.Errorf("organization has child organizations: %w", apperr.ErrFailedPrecondition)
	errNoOtherOwner = fmt.Errorf("this organization cannot be deleted: no other organization that is not being deleted has an active owner: %w", apperr.ErrFailedPrecondition)
	// The cause of these two is for the operator: it goes to the log.
	errHoldsUnread     = fmt.Errorf("the legal holds cannot be read, try again later: %w", apperr.ErrUnavailable)
	errRetentionUnread = fmt.Errorf("the retention of the recordings cannot be read, try again later: %w", apperr.ErrUnavailable)
)

// Delete marks the active organization of its owner p for deletion, when
// confirmName is its exact name, and returns when its data goes at the earliest.
func (l *Lifecycle) Delete(ctx context.Context, p principal.Principal, confirmName string) (time.Time, error) {
	return l.delete(ctx, p.OrgID, deletion{askedBy: &p.UserID, byOwner: true}, func(tx pgx.Tx) (lockedOrg, error) {
		// The account comes before the organization (identity.ensureDeletable), because
		// deleted_by refers to it.
		if err := still(ctx, tx, apperr.ErrPermissionDenied, "SELECT FROM users WHERE id = $1 FOR KEY SHARE", p.UserID); err != nil {
			return lockedOrg{}, err
		}
		o, err := lockAsOwner(ctx, tx, p)
		if err == nil {
			err = orgstate.Check(o.state, o.purging)
		}
		if err == nil && confirmName != o.name {
			err = errConfirmName
		}
		return o, err
	}, func(tx pgx.Tx, _ lockedOrg, purgeAfter *time.Time) error {
		return changedByOwner(ctx, tx, p, "delete", map[string]any{"purge_after": purgeAfter})
	})
}

// DeleteByAdmin is Delete for the active, suspended or blocked organization orgID, which
// no owner can restore then, also when admin is one: a suspension would end that way.
// So deleted_by stays NULL; the audit log of the installation names admin.
func (l *Lifecycle) DeleteByAdmin(ctx context.Context, admin principal.Principal, orgID uuid.UUID) (time.Time, error) {
	return l.delete(ctx, orgID, deletion{askedBy: &admin.UserID}, func(tx pgx.Tx) (lockedOrg, error) {
		o, err := lockAsAdmin(ctx, tx, orgID, admin)
		if err == nil && o.state != orgstate.Suspended && o.state != orgstate.Blocked {
			err = orgstate.Check(o.state, o.purging)
		}
		return o, err
	}, func(tx pgx.Tx, o lockedOrg, purgeAfter *time.Time) error {
		return changedByAdmin(ctx, tx, admin, o, "delete", purgeAfter)
	})
}

// deletion says who deletes: askedBy, an owner (byOwner) or an instance admin, or nobody,
// because the organization is idle.
type deletion struct {
	askedBy       *uuid.UUID
	byOwner, idle bool
}

// turn waits until no other deletion of this replica is under way; done ends the turn.
func (l *Lifecycle) turn(ctx context.Context) (done func(), err error) {
	select {
	case l.deleting <- struct{}{}:
		return func() { <-l.deleting }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// delete marks orgID for deletion as by says. lock locks it for the caller, when its state
// permits the deletion; changed audits it. What must not wait with the organization locked
// is asked before the transaction.
func (l *Lifecycle) delete(ctx context.Context, orgID uuid.UUID, by deletion, lock func(pgx.Tx) (lockedOrg, error),
	changed func(pgx.Tx, lockedOrg, *time.Time) error) (purgeAfter time.Time, err error) {
	if err := l.notHeld(ctx, l.system, orgID); err != nil {
		return time.Time{}, err
	}
	byDefault, err := l.stores.installRetention(ctx)
	if err != nil {
		l.logger.ErrorContext(ctx, "delete organization: the retention of the recording storage cannot be read", "org_id", orgID, "err", err)
		return time.Time{}, errRetentionUnread
	}
	done, err := l.turn(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer done()
	err = l.system(ctx, func(tx pgx.Tx) error {
		o, err := l.lockDeletable(ctx, tx, orgID, lock)
		if err != nil {
			return err
		}
		if purgeAfter, err = markDeleted(ctx, tx, orgID, by, byDefault); err != nil {
			return err
		}
		// Before the sign-out: a temporary membership is locked before its sign-ins. All that
		// comes after it has a limit.
		if tx, err = dbx.EndingSupport(ctx, tx, orgID, uuid.Nil); err != nil {
			return err
		}
		ending := ctx
		if !by.byOwner { // the log of the organization shows no address of an instance admin
			ending = clientip.Hide(ctx)
		}
		if err := l.support.OrgDeleted(ending, tx, orgID); err != nil {
			return err // as it is: a client reads the refusal
		}
		if err := l.signOut(ending, tx, orgID); err != nil {
			return fmt.Errorf("orglife: sign out: %w", err)
		}
		return changed(tx, o, &purgeAfter)
	})
	if errors.Is(err, errNotChanged) {
		err = errNotDeleted
	}
	if err != nil {
		return time.Time{}, err
	}
	return purgeAfter, nil
}

// lockDeletable locks the installation, the accounts of Support and orgID, which may be
// deleted. The legal holds are asked once more, last: one that was set since the first
// look counts.
func (l *Lifecycle) lockDeletable(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lock func(pgx.Tx) (lockedOrg, error)) (lockedOrg, error) {
	if err := orgstate.LockInstallation(ctx, tx); err != nil {
		return lockedOrg{}, err
	}
	if err := l.support.LockRequesters(ctx, tx, orgID); err != nil {
		return lockedOrg{}, fmt.Errorf("orglife: lock the support requesters: %w", err)
	}
	o, err := lock(tx)
	if err != nil {
		return o, err
	}
	if err := deletable(ctx, tx, orgID); err != nil {
		return o, err
	}
	return o, l.notHeld(ctx, in(tx), orgID)
}

// deletable refuses, whoever asks, an organization with a child organization, whatever
// the state of the child is: the child needs its row. orgstate.RequireActive keeps tx from
// missing one that is being created. It refuses when no other organization that is not being
// deleted has an owner who can sign in (orgstate.OwnerRemains): the purge could take
// the last accounts, and an installation always keeps an account. It refuses the
// organization whose key store signs for the installation, and one of an instance admin
// without which nobody could manage the installation (orgstate.AdminRemains). Without an
// instance admin among its members, enabled or not, support aside, its deletion takes away
// nobody who manages. tx has orgstate.LockInstallation.
func deletable(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	remains, err := orgstate.OwnerRemains(ctx, tx, orgID)
	if err != nil {
		return err
	}
	var hasChildren, signs, hasAdmin bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM organization WHERE parent_id = $1), EXISTS (SELECT 1 FROM oauth_signing_key WHERE org_id = $1),
		EXISTS (SELECT 1 FROM membership m JOIN users u ON u.id = m.user_id WHERE m.org_id = $1 AND u.instance_admin
			AND m.support_request_id IS NULL)`, orgID).Scan(&hasChildren, &signs, &hasAdmin); err != nil {
		return fmt.Errorf("orglife: look for child organizations, the signing key and an instance admin: %w", err)
	}
	switch {
	case hasChildren:
		return errHasChildren
	case !remains:
		return errNoOtherOwner
	case signs:
		return errSigningKey
	case !hasAdmin:
		return nil
	}
	if remains, err = orgstate.AdminRemains(ctx, tx, uuid.Nil, orgID); err == nil && !remains {
		err = errLastOfAdmin
	}
	return err
}

// markDeleted sets the state and returns the date of the purge: PendingDeletion
// from now, or later when a recording is kept longer. deleted_by is askedBy only
// for an owner (byOwner). The report of the purge has askedBy and the time for
// organization.purged: for an owner the purge deletes every other trace of them. Its
// reason lets an owner restore an idle organization; each deletion sets it anew.
func markDeleted(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, by deletion, byDefault time.Duration) (purgeAfter time.Time, err error) {
	kept, err := keptUntil(ctx, tx, orgID, byDefault)
	if err != nil {
		return time.Time{}, err
	}
	if err := tx.QueryRow(ctx, `UPDATE organization SET state = $2, deleted_by = CASE WHEN $4 THEN $3::uuid END,
			purge_after = greatest(now() + $5::interval, $6),
			purge_report = coalesce(purge_report, '{}') || jsonb_build_object('deleted_by', $3::uuid, 'deleted_at', now(),
				'reason', CASE WHEN $7 THEN 'idle' END)
		WHERE id = $1 RETURNING purge_after`, orgID, orgstate.PendingDeletion, by.askedBy, by.byOwner, PendingDeletion, kept, by.idle).Scan(&purgeAfter); err != nil {
		return time.Time{}, fmt.Errorf("orglife: mark deleted: %w", err)
	}
	return purgeAfter.UTC(), nil
}

// keptUntil is when the storage of the installation lets the last recording of
// orgID go; nil without one there. byDefault is installRetention: the bucket keeps
// each object that long, also of a recording without retain_until. Only one of a
// session that is live, or may be at a gateway that is away (lost_at), still gets objects;
// one that no gateway finished got the last at the end of its session, or up to two days
// later when the server ended that (gateway_lost): the certificate of a gateway lives a day,
// and then its rest is refused. A purge that is due counts one at a gateway that is away as
// ended, too: that gateway could move the date for ever. Own buckets do not count: a purge
// leaves them alone.
func keptUntil(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, byDefault time.Duration) (until *time.Time, err error) {
	if err := tx.QueryRow(ctx, `SELECT greatest(max(r.retain_until), max(coalesce(r.verified_at,
			CASE WHEN s.lost_at IS NOT NULL AND s.gateway_instance_id IS NOT NULL AND o.state <> 'pending_deletion' THEN now()
				WHEN s.end_reason = 'gateway_lost' THEN least(s.ended_at + interval '2 days', now()) ELSE s.ended_at END, now())) + $2::interval)
		FROM recording r JOIN session s ON s.id = r.session_id JOIN organization o ON o.id = r.org_id WHERE r.org_id = $1 AND r.store NOT LIKE 'org:%'`, orgID, byDefault).Scan(&until); err != nil {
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
// holds cannot be read.
func (l *Lifecycle) notHeld(ctx context.Context, system inSystem, orgID uuid.UUID) error {
	held, err := heldNow(ctx, system, l.holds, l.holdsWait, orgID)
	switch {
	case err != nil:
		l.logger.ErrorContext(ctx, "delete organization: the legal holds cannot be read", "org_id", orgID, "err", err)
		return errHoldsUnread
	case held:
		return errHeld
	}
	return nil
}
