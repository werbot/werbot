package orglife

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

var (
	errOrgNotFound   = fmt.Errorf("organization not found: %w", apperr.ErrNotFound)
	errAlreadyActive = fmt.Errorf("organization is active: %w", apperr.ErrFailedPrecondition)
	errNotPending    = fmt.Errorf("organization is not pending deletion: %w", apperr.ErrFailedPrecondition)
	errAdminRestores = fmt.Errorf("only an instance admin can restore this organization: %w", apperr.ErrFailedPrecondition)
	errNotChanged    = fmt.Errorf("the organization has not been changed, try again later: %w", apperr.ErrUnavailable)
	errNotDeleted    = fmt.Errorf("the organization has not been deleted, try again later: %w", apperr.ErrUnavailable)
	errAdminRequired = fmt.Errorf("instance admin required: %w", apperr.ErrPermissionDenied) // as principal.RequireInstanceAdmin
)

// Lifecycle suspends, deletes and brings back organizations. A deletion only
// marks the organization; orglife.purge removes its data later. The caller has
// checked who asks: an owner for Delete and Restore, an instance admin for the
// other methods. A method looks once more when it holds the organization.
//
// Each change is one transaction of werbot_system: a deletion looks at other
// organizations too. It locks the row of installation, when it needs it, then the
// accounts that it needs (Support, the owner who deletes or restores), then that of organization,
// then anything else.
type Lifecycle struct {
	// RestoreLimit is the limit of organizations of the owner userID who restores
	// orgID (instance.Service.RestoreLimit); nil: none. Set it before the server
	// serves. It is asked before the transaction; check, nil when no limit applies,
	// runs in it with the account of userID locked.
	RestoreLimit func(ctx context.Context, userID, orgID uuid.UUID) (check func(pgx.Tx) error, err error)

	pool    *pgxpool.Pool
	stores  *Stores
	holds   func(context.Context) ([]recordings.Window, error)
	signOut func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error
	support Support
	logger  *slog.Logger

	holdsWait time.Duration
	// deleting has the one deletion of this replica: it keeps a connection and the
	// lock of the installation while holds takes another connection, so more of them
	// could leave none.
	deleting chan struct{}
}

// NewLifecycle returns a Lifecycle. holds are the legal holds of all
// organizations (session.Locks.HoldWindows); signOut ends every sign-in to an
// organization in tx (identity.Service.RevokeOrgSessions).
func NewLifecycle(pool *pgxpool.Pool, stores *Stores, holds func(context.Context) ([]recordings.Window, error),
	signOut func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error, support Support, logger *slog.Logger) *Lifecycle {
	return &Lifecycle{pool: pool, stores: stores, holds: holds, signOut: signOut, support: support, logger: logger, holdsWait: holdsWait,
		deleting: make(chan struct{}, 1)}
}

// Suspend suspends the active organization orgID and signs everybody out of it; a blocked
// one can be read again then. A support access stays: its time goes on, and support signs
// in again to read, as a member does.
func (l *Lifecycle) Suspend(ctx context.Context, admin principal.Principal, orgID uuid.UUID) error {
	return l.system(ctx, func(tx pgx.Tx) error {
		return l.stop(ctx, tx, admin, orgID, orgstate.Suspended, orgstate.ErrBlocked, "suspend")
	})
}

// Block is Suspend that closes reading too. An active or a suspended organization is
// blocked. A managed service provider leaves the organizations that it manages: its
// entries into them end and those that wait are closed (Support).
func (l *Lifecycle) Block(ctx context.Context, admin principal.Principal, orgID uuid.UUID) error {
	return l.system(ctx, func(tx pgx.Tx) error {
		if err := l.support.LockEntrants(ctx, tx, orgID); err != nil {
			return fmt.Errorf("orglife: lock who is in the child organizations: %w", err)
		}
		return l.stop(ctx, tx, admin, orgID, orgstate.Blocked, orgstate.ErrSuspended, "block")
	})
}

// stop gives the active organization orgID, or one whose refusal is from, the state to,
// signs everybody out of it and audits verb.
func (l *Lifecycle) stop(ctx context.Context, tx pgx.Tx, admin principal.Principal, orgID uuid.UUID, to string, from error, verb string) error {
	o, err := lockAsAdmin(ctx, tx, orgID, admin)
	if err == nil {
		err = orgstate.Check(o.state, o.purging)
	}
	if err != nil && !errors.Is(err, from) {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE organization SET state = $2 WHERE id = $1", orgID, to); err != nil {
		return fmt.Errorf("orglife: %s: %w", verb, err)
	}
	ending := clientip.Hide(ctx) // no log of an organization shows an address of an instance admin
	if to == orgstate.Blocked {
		if tx, err = l.support.OrgBlocked(ending, tx, orgID); err != nil {
			return err // as it is: a client reads the refusal
		}
	}
	if err := l.signOut(ending, tx, orgID); err != nil {
		return fmt.Errorf("orglife: sign out: %w", err)
	}
	if err := orgstate.RequireAdmin(ctx, tx, admin.UserID); err != nil { // the sign-out can have waited
		return err
	}
	return changedByAdmin(ctx, tx, admin, o, verb, nil)
}

// Resume makes the suspended, blocked or deleted organization orgID active, unless its
// purge has begun.
func (l *Lifecycle) Resume(ctx context.Context, admin principal.Principal, orgID uuid.UUID) error {
	return l.system(ctx, func(tx pgx.Tx) error {
		o, err := lockAsAdmin(ctx, tx, orgID, admin)
		switch {
		case err != nil:
			return err
		case o.purging:
			return orgstate.ErrPurging
		case o.state == orgstate.Active:
			return errAlreadyActive
		}
		if err := activate(ctx, tx, orgID); err != nil {
			return err
		}
		return changedByAdmin(ctx, tx, admin, o, "resume", nil)
	})
}

// Restore takes the deletion of the organization of its owner p back, unless
// its purge has begun, only an instance admin may do it (lockedOrg.deletedByOwner)
// or RestoreLimit refuses.
func (l *Lifecycle) Restore(ctx context.Context, p principal.Principal) error {
	var check func(pgx.Tx) error
	if l.RestoreLimit != nil {
		var err error
		if check, err = l.RestoreLimit(ctx, p.UserID, p.OrgID); err != nil {
			return err
		}
	}
	return l.system(ctx, func(tx pgx.Tx) error {
		o, err := lockToRestore(ctx, tx, p, check != nil)
		switch {
		case err != nil:
			return err
		case o.purging:
			return orgstate.ErrPurging
		case o.state != orgstate.PendingDeletion:
			return errNotPending
		case !o.deletedByOwner:
			return errAdminRestores
		}
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		if err := activate(ctx, tx, p.OrgID); err != nil {
			return err
		}
		return changedByOwner(ctx, tx, p, "restore", nil)
	})
}

// system is one try: errNotChanged says that the database gave up a wait for locks.
func (l *Lifecycle) system(ctx context.Context, fn func(tx pgx.Tx) error) error {
	err := dbx.System(ctx, l.pool, dbx.ReasonInstance, fn)
	if ctx.Err() == nil && apperr.IsBusy(err) {
		l.logger.WarnContext(ctx, "database busy: a change of an organization is given up", "err", err)
		return errNotChanged
	}
	return err
}

func activate(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	if _, err := tx.Exec(ctx, "UPDATE organization SET state = $2, purge_after = NULL, deleted_by = NULL WHERE id = $1", orgID, orgstate.Active); err != nil {
		return fmt.Errorf("orglife: activate: %w", err)
	}
	return nil
}

// changedByOwner audits "organization.<verb>" by the owner p and tells the
// replicas.
func changedByOwner(ctx context.Context, tx pgx.Tx, p principal.Principal, verb string, data map[string]any) error {
	if err := auditlog.Write(ctx, tx, auditlog.Event{OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: "organization." + verb,
		TargetType: "organization", TargetID: p.OrgID.String(), IP: clientip.From(ctx), Data: data}); err != nil {
		return err
	}
	return notifyState(ctx, tx, p.OrgID)
}

// changedByAdmin audits a change by an instance admin and tells the replicas:
// "instance.org.<verb>" with who did it in the audit log of the installation, and
// "organization.<verb>" by the system in that of o, as for the removal of a member
// by an instance admin. So the admin does not count as active in o.
func changedByAdmin(ctx context.Context, tx pgx.Tx, admin principal.Principal, o lockedOrg, verb string, purgeAfter *time.Time) error {
	inOrg, inInstance := map[string]any{"by": "instance_admin"}, map[string]any{"org_id": o.id, "name": o.name}
	if purgeAfter != nil {
		inOrg["purge_after"], inInstance["purge_after"] = purgeAfter, purgeAfter
	}
	for _, e := range []auditlog.Event{
		{OrgID: &o.id, ActorKind: "system", Action: "organization." + verb, Data: inOrg},
		{ActorUserID: &admin.UserID, ActorKind: "user", Action: "instance.org." + verb, IP: clientip.From(ctx), Data: inInstance},
	} {
		e.TargetType, e.TargetID = "organization", o.id.String()
		if err := auditlog.Write(ctx, tx, e); err != nil {
			return err
		}
	}
	return notifyState(ctx, tx, o.id)
}

// notifyState makes the gateways get another snapshot and the replicas forget
// what they keep of the organization.
func notifyState(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	for _, channel := range []string{pgnotify.OrgChanged, pgnotify.OrgStateChanged} {
		if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", channel, orgID.String()); err != nil {
			return fmt.Errorf("orglife: notify: %w", err)
		}
	}
	return nil
}
