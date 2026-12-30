package orglife

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/pgnotify"
)

var (
	errNoParent = fmt.Errorf("organization has no parent: %w", apperr.ErrFailedPrecondition)
	errNoOwner  = fmt.Errorf("organization has no enabled owner: invite one first with werbot-server invite-owner: %w", apperr.ErrFailedPrecondition)
)

// Detached is what Detach did: Name was a child of ParentID, whose Quotas are gone.
type Detached struct {
	Name, ParentName string
	ParentID         uuid.UUID
	Quotas           map[string]int64
}

// Detach takes the child orgID away from its parent, for whoever runs the server. The
// accesses of the parent end and its requests expire, its quotas go, and msp_access is
// "approval" again. Everything else of the child stays, members from the parent too.
// It is refused without a parent, without an enabled owner, who would be the only one to
// decide, and for an organization that is blocked or being deleted. The audit logs of the
// child, of the parent and of the installation get an event each, by the system: nobody
// counts as active by it.
func (l *Lifecycle) Detach(ctx context.Context, orgID uuid.UUID) (out Detached, err error) {
	err = l.system(ctx, func(tx pgx.Tx) error {
		if err := l.support.LockRequesters(ctx, tx, orgID); err != nil {
			return fmt.Errorf("orglife: lock the support requesters: %w", err)
		}
		if out, err = lockChild(ctx, tx, orgID); err != nil {
			return err
		}
		if tx, err = dbx.EndingSupport(ctx, tx, orgID, uuid.Nil); err != nil {
			return err
		}
		if err := l.support.OrgDetached(ctx, tx, orgID); err != nil { // its events name the parent
			return err
		}
		if out.Quotas, err = cutTies(ctx, tx, orgID); err != nil {
			return err
		}
		return auditDetached(ctx, tx, orgID, out)
	})
	return out, err
}

// Detachable names orgID and its parent, or refuses as Detach would. It changes nothing.
func (l *Lifecycle) Detachable(ctx context.Context, orgID uuid.UUID) (out Detached, err error) {
	err = l.system(ctx, func(tx pgx.Tx) error {
		out, err = lockChild(ctx, tx, orgID)
		return err
	})
	return out, err
}

// lockChild locks orgID, reads it and its parent, and refuses what cannot be detached.
func lockChild(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (out Detached, err error) {
	if err := orgstate.LockNotDeleted(ctx, tx, orgID); err != nil {
		return out, err
	}
	var parent *uuid.UUID
	var owned bool
	err = tx.QueryRow(ctx, `SELECT o.name, p.id, coalesce(p.name, ''), EXISTS (SELECT 1 FROM membership m
			WHERE m.org_id = o.id AND m.role = 'owner' AND m.disabled_at IS NULL AND m.support_request_id IS NULL)
		FROM organization o LEFT JOIN organization p ON p.id = o.parent_id WHERE o.id = $1`, orgID).Scan(&out.Name, &parent, &out.ParentName, &owned)
	switch {
	case err != nil:
		return out, fmt.Errorf("orglife: read the parent: %w", err)
	case parent == nil:
		return out, errNoParent
	case !owned:
		return out, errNoOwner
	}
	out.ParentID = *parent
	return out, nil
}

// cutTies clears the parent of orgID with what the parent has set there, and returns the
// quotas that it removed. organization_parent_check lets that pass only for the
// organization in werbot.detach_org.
func cutTies(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (map[string]int64, error) {
	for _, sql := range []string{
		"SELECT set_config('werbot.detach_org', $1::uuid::text, true)",
		"UPDATE organization SET parent_id = NULL WHERE id = $1",
		"UPDATE org_setting SET msp_access = 'approval' WHERE org_id = $1",
	} {
		if _, err := tx.Exec(ctx, sql, orgID); err != nil {
			return nil, fmt.Errorf("orglife: detach: %w", err)
		}
	}
	quotas := map[string]int64{}
	rows, _ := tx.Query(ctx, `DELETE FROM org_limit WHERE org_id = $1 AND set_by LIKE 'msp:%' RETURNING "limit", value`, orgID) // the error is that of ForEachRow
	var limit string
	var value int64
	if _, err := pgx.ForEachRow(rows, []any{&limit, &value}, func() error { quotas[limit] = value; return nil }); err != nil {
		return nil, fmt.Errorf("orglife: remove the quotas: %w", err)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", pgnotify.OrgPlanChanged, orgID.String()); err != nil {
		return nil, fmt.Errorf("orglife: notify: %w", err)
	}
	return quotas, nil
}

// auditDetached records in the three journals that orgID is no child any more.
func auditDetached(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, d Detached) error {
	const via = "werbot-server"
	for _, e := range []auditlog.Event{
		{OrgID: &orgID, Action: "organization.detach", Data: map[string]any{"via": via, "limits": d.Quotas, "msp_parent_org_id": d.ParentID, "msp_parent_org_name": d.ParentName}},
		{OrgID: &d.ParentID, Action: "msp.child.detach", Data: map[string]any{"via": via, "child_id": orgID, "name": d.Name}},
		{Action: "instance.org.detach", Data: map[string]any{"via": via, "org_id": orgID, "name": d.Name, "parent_id": d.ParentID}},
	} {
		e.ActorKind, e.TargetType, e.TargetID = "system", "organization", orgID.String()
		if err := auditlog.Write(ctx, tx, e); err != nil {
			return err
		}
	}
	return nil
}
