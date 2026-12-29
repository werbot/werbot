package orglife

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/orgstate"
)

// lastStatement replaces statement_timeout for the deletion of the organization,
// which takes the tables along that refuse to be emptied before (PurgeOrder).
const lastStatement = orgTurn

var (
	errStillRunning = errors.New("orglife: purge: jobs of the organization still run")
	errLastAccount  = errors.New("orglife: purge: no account would be left in the installation")
)

// last deletes the organization and the accounts of its members who belong to no
// other one, and says in the audit log of the installation what the purge did and what
// it leaves. It is one transaction: when anything fails nothing of it happened. The
// locks are those of lastLook, then the rows that go: what else hangs on the organization,
// and for each account its agents.
func (r *purgeRun) last(ctx context.Context) error {
	err := r.system(ctx, func(tx pgx.Tx) error {
		if err := r.lastLook(ctx, tx); err != nil {
			return err
		}
		members, err := r.deleteOrg(ctx, tx)
		if err != nil {
			return err
		}
		accounts, err := r.deps.DeleteAccounts(ctx, tx, members)
		if err != nil {
			return fmt.Errorf("orglife: purge: accounts: %w", err)
		}
		if err := accountRemains(ctx, tx); err != nil {
			return err
		}
		if err := r.audit(ctx, tx, "organization.purged", map[string]any{"org_id": r.org, "name": r.name,
			"deleted_by": r.report.DeletedBy, "deleted_at": r.report.DeletedAt, "rows": r.report.Rows,
			"objects": r.report.Objects, "objects_locked": r.report.locked(), "accounts": accounts,
			"hooks_failed": append([]string{}, r.report.HooksFailed...), "left": r.report.leaves(),
			"modules_left": maps.Collect(maps.All(r.report.ModulesLeft)), "modules_left_complete": len(r.report.HooksFailed) == 0}); err != nil {
			return err
		}
		if err := notifyState(ctx, tx, r.org); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, endAccesses, members); err != nil {
			return fmt.Errorf("orglife: purge: support access of the members: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.forget()
	r.logger.InfoContext(ctx, "an organization is purged", "org_id", r.org, "rows", r.report.Rows, "objects", r.report.Objects,
		"objects_locked", r.report.locked())
	return nil
}

// endAccesses ends the support access of the members, by the id of the person as everybody who
// ends those of several people. The trigger of the memberships (support_access_over) would do
// it in the order of the rows. It is the last statement: whoever ends one of these accesses
// waits for no other work of the purge.
const endAccesses = `SELECT support_end_all(id, 'requester_removed') FROM (SELECT unnest($1::uuid[]) AS id ORDER BY id) m`

// accountRemains refuses to delete the last accounts of the installation, whatever was
// asked before: the last one stays, because nobody could manage the installation without it.
func accountRemains(ctx context.Context, tx pgx.Tx) error {
	var remains bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM users)").Scan(&remains); err != nil {
		return fmt.Errorf("orglife: purge: look for accounts: %w", err)
	}
	if !remains {
		return &hindrance{reason: hinderLastAccount, err: errLastAccount, postpone: true}
	}
	return nil
}

// queueAccounts stands alone in the queue of the account of each member, by id. A session
// start and the deletion of an account stand there before they lock the account.
const queueAccounts = `SELECT pg_advisory_xact_lock(support_end_queue('00000000-0000-0000-0000-000000000000', user_id))
	FROM (SELECT user_id FROM membership WHERE org_id = $1 ORDER BY user_id) m`

// lockMembers locks the installation, stands alone in the queue of the account of each
// member (support_end_queue), and locks the accounts in the order of their ids, and their
// memberships. The organization comes after them. It is the order of the
// deletion of an account (identity.ensureDeletable) and of a deprovisioning, which locks
// the enabled owners before the member: both write to the audit log of the organization at
// their end.
func (r *purgeRun) lockMembers(ctx context.Context, tx pgx.Tx) error {
	if err := orgstate.LockInstallation(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, queueAccounts, r.org); err != nil {
		return fmt.Errorf("orglife: purge: queue for the accounts of the members: %w", err)
	}
	for _, rows := range []string{
		"users WHERE id IN (SELECT user_id FROM membership WHERE org_id = $1) ORDER BY id",
		"membership WHERE org_id = $1 ORDER BY (role = 'owner' AND disabled_at IS NULL) DESC, user_id",
	} {
		if _, err := tx.Exec(ctx, "SELECT FROM "+rows+" FOR UPDATE", r.org); err != nil {
			return fmt.Errorf("orglife: purge: lock the members: %w", err)
		}
	}
	return nil
}

// lastLook locks the members and the organization, and asks once more what forbids to
// delete it. Whoever sets a legal hold from now on waits, and finds no organization.
func (r *purgeRun) lastLook(ctx context.Context, tx pgx.Tx) error {
	if err := r.lockMembers(ctx, tx); err != nil {
		return err
	}
	started, err := r.lock(ctx, tx)
	if err == nil && !started {
		err = errNotDue
	}
	if err == nil {
		err = r.purgeable(ctx, tx)
	}
	if err == nil {
		err = r.notHeld(ctx, in(tx))
	}
	if err == nil {
		err = r.noJobs(ctx, tx)
	}
	if former := r.report.former(); err == nil && len(former) > 0 {
		// Its setting can come back, or an operator gives it up (LeaveStorage).
		err = &hindrance{reason: hinderFormer, err: formerError(former), data: map[string]any{"stores": former}}
	}
	return err
}

// formerError says what an operator can do about the storages former.
func formerError(former []purgeRemains) error {
	names := make([]string, len(former))
	for i, at := range former {
		names[i] = strconv.Quote(at.Store)
	}
	return fmt.Errorf("orglife: purge: the installation does not use the storage %s now, which can have objects of the organization: "+
		"set it again, or give it up with werbot-server purge-leave-storage, also when it is the one in use under another name", strings.Join(names, ", "))
}

// noJobs deletes the jobs that came since the step for them. One that runs would come
// back to the queue when it fails.
func (r *purgeRun) noJobs(ctx context.Context, tx pgx.Tx) error {
	if err := r.deleteJobs(ctx, tx); err != nil {
		return err
	}
	var running bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM river_job WHERE "+ofOrg+")", r.org).Scan(&running); err != nil {
		return fmt.Errorf("orglife: purge: jobs: %w", err)
	}
	if running {
		return &hindrance{reason: hinderJobs, err: errStillRunning, again: true}
	}
	return nil
}

// deleteOrg deletes the row of the organization with everything that hangs on it, and
// returns who its members were.
func (r *purgeRun) deleteOrg(ctx context.Context, tx pgx.Tx) (members []uuid.UUID, err error) {
	rows, err := tx.Query(ctx, "SELECT user_id FROM membership WHERE org_id = $1", r.org)
	if err != nil {
		return nil, fmt.Errorf("orglife: purge: members: %w", err)
	}
	if members, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil {
		return nil, fmt.Errorf("orglife: purge: members: %w", err)
	}
	var before string
	if err := tx.QueryRow(ctx, "SELECT current_setting('statement_timeout')").Scan(&before); err != nil {
		return nil, fmt.Errorf("orglife: purge: timeout: %w", err)
	}
	if err := statementTimeout(ctx, tx, fmt.Sprintf("%dms", lastStatement/time.Millisecond)); err != nil {
		return nil, err
	}
	tag, err := tx.Exec(ctx, "DELETE FROM organization WHERE id = $1 AND purge_started_at IS NOT NULL", r.org)
	if err != nil {
		return nil, fmt.Errorf("orglife: purge: organization: %w", err)
	}
	if tag.RowsAffected() != 1 { // the row is locked: only a trigger can keep it
		return nil, &hindrance{reason: hinderTables, err: errors.New("orglife: purge: a trigger keeps the row of the organization")}
	}
	if err := statementTimeout(ctx, tx, before); err != nil {
		return nil, err
	}
	return members, r.nothingLeft(ctx, tx)
}

func statementTimeout(ctx context.Context, tx pgx.Tx, value string) error {
	if _, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", value); err != nil {
		return fmt.Errorf("orglife: purge: timeout: %w", err)
	}
	return nil
}

// nothingLeft looks for rows of the organization in every table, once it is gone: the
// last statement must have reached what the steps before left, what somebody added
// since, and what a trigger kept without a word.
func (r *purgeRun) nothingLeft(ctx context.Context, tx pgx.Tx) error {
	looks := make([]string, len(r.tables))
	for i, t := range r.tables {
		looks[i] = fmt.Sprintf("SELECT '%s' AS name WHERE EXISTS (SELECT 1 FROM %s WHERE org_id = $1)", strings.ReplaceAll(t, "'", "''"),
			pgx.Identifier{"public", t}.Sanitize())
	}
	var left string
	if err := tx.QueryRow(ctx, "SELECT coalesce(string_agg(name, ', '), '') FROM ("+strings.Join(looks, " UNION ALL ")+") x", r.org).Scan(&left); err != nil {
		return fmt.Errorf("orglife: purge: look for rows: %w", err)
	}
	if left != "" {
		return &hindrance{reason: hinderTables, err: fmt.Errorf("orglife: purge: rows of the organization stay in %s", left)}
	}
	return nil
}
