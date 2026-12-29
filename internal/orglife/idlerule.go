package orglife

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
)

// errNotIdle leaves an organization alone without a word: it is used, not on Free, or not due.
var errNotIdle = errors.New("orglife: idle: not idle")

// idleStage is how far an idle organization is.
type idleStage string

const (
	idleUnwarned idleStage = "unwarned" // no letter has left within idleMemory
	idleWaiting  idleStage = "waiting"  // the owners still have time, or a letter is on its way
	idleDue      idleStage = "due"      // the last day that a letter named is over
)

// idleOrg is an organization of idleRule.
type idleOrg struct {
	id    uuid.UUID
	stage idleStage
}

// idleRule selects the organizations that nobody has used for IdleAfter, by all that the
// database knows; ready asks for the rest. $1 is IdleAfter, $2 IdleNotice, $3 idleMemory.
//
// Unused is one that is active, belongs to no MSP, has an enabled owner, and has never had
// a resource, a gateway or a session that is still there. Nobody was active in it: no row
// of usage_daily, which has whole UTC days, and no sign-in of a browser or the CLI that was
// used, as one that only reads leaves no other trace. Support does not count, unless it is
// there now. The time begins anew when an instance admin or an owner brought it back, or an
// MSP let it go. The audit log of the installation has that too: a plan can keep that of
// the organization for less than IdleAfter.
//
// The time of a letter counts from the newest one, in whole UTC days after it, because it
// names a day. One to somebody who is no enabled owner any more does not count: nobody who
// is left would know. A letter that is on its way stops the deletion until it has left or
// failed.
const idleRule = `SELECT o.id, CASE
		WHEN EXISTS (SELECT 1 FROM river_job j WHERE j.kind = '` + idleNoticeKind + `' AND j.finalized_at IS NULL AND j.args->>'org_id' = o.id::text) THEN 'waiting'
		WHEN n.sent IS NULL THEN 'unwarned'
		WHEN date_trunc('day', n.sent, 'UTC') + $2::interval + interval '1 day' <= now() THEN 'due'
		ELSE 'waiting' END
	FROM organization o CROSS JOIN LATERAL (SELECT max(e.created_at) AS sent FROM audit_event e
		WHERE e.org_id = o.id AND e.action = '` + idleNoticeAction + `' AND e.created_at > now() - $3::interval
			AND EXISTS (SELECT 1 FROM membership m WHERE m.org_id = o.id AND m.user_id::text = e.data->>'user_id' AND m.role = 'owner' AND m.disabled_at IS NULL)) n
	WHERE o.state = 'active' AND o.parent_id IS NULL AND o.created_at < now() - $1::interval
	AND NOT EXISTS (SELECT 1 FROM resource r WHERE r.org_id = o.id)
	AND NOT EXISTS (SELECT 1 FROM gateway_instance g WHERE g.org_id = o.id)
	AND NOT EXISTS (SELECT 1 FROM session s WHERE s.org_id = o.id)
	AND EXISTS (SELECT 1 FROM membership m WHERE m.org_id = o.id AND m.role = 'owner' AND m.disabled_at IS NULL)
	AND NOT EXISTS (SELECT 1 FROM membership m WHERE m.org_id = o.id AND m.support_request_id IS NOT NULL AND m.disabled_at IS NULL AND m.expires_at > now())
	AND NOT EXISTS (SELECT 1 FROM usage_daily d WHERE d.org_id = o.id AND d.day >= ((now() - $1::interval) AT TIME ZONE 'UTC')::date)
	AND NOT EXISTS (SELECT 1 FROM user_session b JOIN membership m ON m.org_id = b.org_id AND m.user_id = b.user_id
		WHERE b.org_id = o.id AND m.support_request_id IS NULL AND b.last_seen_at > now() - $1::interval)
	AND NOT EXISTS (SELECT 1 FROM cli_session c JOIN membership m ON m.org_id = c.org_id AND m.user_id = c.user_id
		WHERE c.org_id = o.id AND m.support_request_id IS NULL AND c.last_used_at > now() - $1::interval)
	AND NOT EXISTS (SELECT 1 FROM audit_event e WHERE e.org_id = o.id AND e.created_at > now() - $1::interval
		AND e.action IN ('organization.resume', 'organization.restore', 'organization.detach'))
	AND NOT EXISTS (SELECT 1 FROM audit_event e WHERE e.org_id IS NULL AND e.created_at > now() - $1::interval
		AND e.action IN ('instance.org.resume', 'instance.org.detach') AND e.data->>'org_id' = o.id::text)`

// idleOrgs runs idleRule, with the condition and on its argument.
func idleOrgs(ctx context.Context, tx pgx.Tx, and string, args ...any) ([]idleOrg, error) {
	rows, _ := tx.Query(ctx, idleRule+and, append([]any{IdleAfter, IdleNotice, idleMemory}, args...)...)
	orgs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (o idleOrg, err error) { return o, row.Scan(&o.id, &o.stage) })
	if err != nil {
		return nil, fmt.Errorf("orglife: idle: look for organizations: %w", err)
	}
	return orgs, nil
}

func (i *Idle) candidates(ctx context.Context) (orgs []idleOrg, err error) {
	err = i.life.system(ctx, func(tx pgx.Tx) (err error) {
		orgs, err = idleOrgs(ctx, tx, " ORDER BY random()")
		return err
	})
	return orgs, err
}

// lockIdle locks orgID and asks idleRule again; now gets the answer.
func lockIdle(ctx context.Context, orgID uuid.UUID, now *idleOrg) func(pgx.Tx) (lockedOrg, error) {
	return func(tx pgx.Tx) (lockedOrg, error) {
		o, err := lockOrg(ctx, tx, orgID)
		if err != nil {
			return o, err
		}
		found, err := idleOrgs(ctx, tx, " AND o.id = $4", orgID)
		if err == nil && len(found) == 0 {
			err = errNotIdle
		}
		if err == nil {
			*now = found[0]
		}
		return o, err
	}
}

// free is the plan of orgID, which must be Free. Without an answer it is an error.
func (i *Idle) free(ctx context.Context, orgID uuid.UUID) (IdlePlan, error) {
	plan, err := i.deps.Plan(ctx, orgID)
	if err == nil && !plan.Free() {
		err = errNotIdle
	}
	return plan, err
}

// ready calls then in a transaction that holds orgID, when everything that a deletion
// asks says yes now: nobody gets a letter about one that would be refused.
func (i *Idle) ready(ctx context.Context, orgID uuid.UUID, then func(pgx.Tx, idleOrg) error) error {
	if _, err := i.free(ctx, orgID); err != nil {
		return err
	}
	if err := i.life.notHeld(ctx, i.life.system, orgID); err != nil {
		return err
	}
	done, err := i.life.turn(ctx)
	if err != nil {
		return err
	}
	defer done()
	return i.life.system(ctx, func(tx pgx.Tx) error {
		var now idleOrg
		if _, err := i.life.lockDeletable(ctx, tx, orgID, lockIdle(ctx, orgID, &now)); err != nil {
			return err
		}
		return then(tx, now)
	})
}

// delete marks orgID, whose letter is old enough, for deletion. Its owner can restore it.
func (i *Idle) delete(ctx context.Context, orgID uuid.UUID) error {
	plan, err := i.free(ctx, orgID)
	if err != nil {
		return err
	}
	_, err = i.life.delete(ctx, orgID, deletion{idle: true}, func(tx pgx.Tx) (lockedOrg, error) {
		var now idleOrg
		o, err := lockIdle(ctx, orgID, &now)(tx)
		if err == nil && now.stage != idleDue {
			err = errNotIdle
		}
		return o, err
	}, func(tx pgx.Tx, o lockedOrg, purgeAfter *time.Time) error {
		if err := i.tellDeleted(ctx, tx, o, *purgeAfter); err != nil {
			return err
		}
		if err := auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "system", Action: "organization.delete",
			TargetType: "organization", TargetID: orgID.String(), Data: map[string]any{"by": "idle", "purge_after": purgeAfter}}); err != nil {
			return err
		}
		if err := notifyState(ctx, tx, orgID); err != nil {
			return err
		}
		return plan.Confirmed() // last: a plan that changed meanwhile keeps the organization
	})
	return err
}
