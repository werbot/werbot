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
	errOrgNotFound    = fmt.Errorf("organization not found: %w", apperr.ErrNotFound)
	errAlreadyActive  = fmt.Errorf("organization is active: %w", apperr.ErrFailedPrecondition)
	errNotPending     = fmt.Errorf("organization is not pending deletion: %w", apperr.ErrFailedPrecondition)
	errDeletedByAdmin = fmt.Errorf("organization deleted by instance admin: %w", apperr.ErrFailedPrecondition)
)

// Lifecycle suspends, deletes and brings back organizations. A deletion only
// marks the organization; orglife.purge removes its data later. The caller has
// checked who asks: an owner for Delete and Restore, an instance admin for the
// other methods.
//
// Each change is one transaction of werbot_system: a deletion looks at other
// organizations too. It locks the row of installation, when it needs it, then
// that of organization, then anything else.
type Lifecycle struct {
	pool    *pgxpool.Pool
	stores  *Stores
	holds   func(context.Context) ([]recordings.Window, error)
	signOut func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error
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
	signOut func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error, logger *slog.Logger) *Lifecycle {
	return &Lifecycle{pool: pool, stores: stores, holds: holds, signOut: signOut, logger: logger, holdsWait: holdsWait,
		deleting: make(chan struct{}, 1)}
}

// Suspend suspends the active organization orgID and signs everybody out of it.
func (l *Lifecycle) Suspend(ctx context.Context, admin principal.Principal, orgID uuid.UUID) error {
	return l.system(ctx, func(tx pgx.Tx) error {
		o, err := lockOrg(ctx, tx, orgID)
		if err == nil {
			err = orgstate.Check(o.state, o.purging)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE organization SET state = $2 WHERE id = $1", orgID, orgstate.Suspended); err != nil {
			return fmt.Errorf("orglife: suspend: %w", err)
		}
		if err := l.signOut(ctx, tx, orgID); err != nil {
			return fmt.Errorf("orglife: sign out: %w", err)
		}
		return changedByAdmin(ctx, tx, admin, o, "suspend", nil)
	})
}

// Resume makes the suspended or deleted organization orgID active, unless its
// purge has begun.
func (l *Lifecycle) Resume(ctx context.Context, admin principal.Principal, orgID uuid.UUID) error {
	return l.system(ctx, func(tx pgx.Tx) error {
		o, err := lockOrg(ctx, tx, orgID)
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
// its purge has begun or somebody who is no owner of it asked for the deletion.
func (l *Lifecycle) Restore(ctx context.Context, p principal.Principal) error {
	return l.system(ctx, func(tx pgx.Tx) error {
		o, err := lockOrg(ctx, tx, p.OrgID)
		switch {
		case err != nil:
			return err
		case o.purging:
			return orgstate.ErrPurging
		case o.state != orgstate.PendingDeletion:
			return errNotPending
		case !o.deletedByOwner:
			return errDeletedByAdmin
		}
		if err := activate(ctx, tx, p.OrgID); err != nil {
			return err
		}
		return changedByOwner(ctx, tx, p, "restore", nil)
	})
}

func (l *Lifecycle) system(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return dbx.System(ctx, l.pool, dbx.ReasonInstance, fn)
}

// lockedOrg is a row of organization that the transaction holds.
type lockedOrg struct {
	id          uuid.UUID
	name, state string
	purging     bool
	// deletedByOwner: who asked for the deletion has the role owner. It is false
	// when that account is gone: nobody can tell any more.
	deletedByOwner bool
}

// lockOrg locks the row of orgID as a start of an export does (exportDue).
func lockOrg(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (lockedOrg, error) {
	o := lockedOrg{id: orgID}
	err := tx.QueryRow(ctx, `SELECT name, state, purge_started_at IS NOT NULL,
			EXISTS (SELECT 1 FROM membership m WHERE m.org_id = o.id AND m.user_id = o.deleted_by AND m.role = 'owner')
		FROM organization o WHERE id = $1 FOR NO KEY UPDATE OF o`, orgID).Scan(&o.name, &o.state, &o.purging, &o.deletedByOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, errOrgNotFound
	}
	if err != nil {
		return o, fmt.Errorf("orglife: lock organization: %w", err)
	}
	return o, nil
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
// "instance.org.<verb>" with who did it in the journal of the installation, and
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
