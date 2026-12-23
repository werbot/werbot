package orglife

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestPurgeRemovesJobs: the jobs of A go, whatever they wait for, those of B stay. One
// that runs keeps A there for another minute; it does not come back to the queue then.
func TestPurgeRemovesJobs(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	for _, state := range []string{"scheduled", "retryable", "completed", "discarded", "cancelled", "pending"} {
		r.job(t, r.a, state)
		r.job(t, r.b, state)
	}
	r.job(t, r.a, "running")
	require.True(t, r.run(t), "soon again")
	require.False(t, r.gone(t))
	assert.Equal(t, 1, r.jobs(t, r.a))
	assert.Equal(t, []string{blocked + "jobs_running"}, r.events(t))
	require.True(t, r.run(t))
	assert.Empty(t, r.events(t))
	r.exec(t, "UPDATE river_job SET state = 'retryable' WHERE args->>'org_id' = $1", r.a.ID.String())
	require.False(t, r.run(t))
	r.requirePurged(t)
	assert.Equal(t, 7, r.jobs(t, r.b))
}

// TestPurgeWaitsForExport: an attempt whose server crashed can store its object until its
// time is over, also when its row says that it failed.
func TestPurgeWaitsForExport(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	id := one[uuid.UUID](t, r.rig, "INSERT INTO org_export (org_id, status, failure_code) VALUES ($1, 'failed', 'interrupted') RETURNING id", r.a.ID)
	r.exec(t, `INSERT INTO river_job (kind, queue, state, args, max_attempts, attempt, attempted_at, finalized_at)
		VALUES ('orglife.export', 'org_export', 'discarded', jsonb_build_object('org_id', $1::text, 'export_id', $2::text), 5, 1, now() - interval '6 hours', now())`,
		r.a.ID.String(), id.String())
	require.False(t, r.run(t))
	require.False(t, r.begun(t))
	assert.Equal(t, []string{blocked + "export_running"}, r.events(t))
	r.exec(t, "UPDATE river_job SET attempted_at = now() - interval '7 hours' WHERE kind = 'orglife.export'")
	require.False(t, r.run(t))
	r.requirePurged(t)
}

// TestPurgeDeadlock: the last transaction and the end of an export of B that a member of A
// asked for wait for each other, and PostgreSQL ends the purge. Nothing of it happened,
// nobody is told, and the next run comes soon and ends the purge.
func TestPurgeDeadlock(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.exec(t, "UPDATE org_export SET requested_by = $2 WHERE org_id = $1", r.b.ID, r.a.Owner)
	others := r.unnamed(t, "")
	finish, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = finish.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = finish.Exec(t.Context(), "UPDATE org_export SET bytes = bytes WHERE org_id = $1", r.b.ID)
	require.NoError(t, err)

	finished := make(chan error, 1)
	accounts := r.purger.deps.DeleteAccounts
	r.purger.deps.DeleteAccounts = func(ctx context.Context, tx pgx.Tx, users []uuid.UUID) (int, error) {
		_, err := tx.Exec(ctx, "SELECT FROM users WHERE id = ANY($1) FOR UPDATE", users) // as identity does
		assert.NoError(t, err)
		go func() {
			_, err := finish.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR KEY SHARE", r.a.Owner)
			finished <- err
		}()
		r.waitLock(t, 1)
		time.Sleep(1200 * time.Millisecond) // past deadlock_timeout: the later one of the two finds the deadlock
		return accounts(ctx, tx, users)
	}
	require.True(t, r.run(t), "soon again")
	require.NoError(t, <-finished)
	require.NoError(t, finish.Commit(t.Context()))
	require.False(t, r.gone(t))
	assert.Empty(t, r.events(t))
	assert.Equal(t, others["users"], r.unnamed(t, "")["users"])
	assert.Equal(t, 3, r.rig.named(t, r.a.ID)["membership"])

	r.purger.deps.DeleteAccounts = accounts
	require.False(t, r.run(t))
	r.requirePurged(t)
	assert.Equal(t, "", one[string](t, r.rig, "SELECT coalesce(max(requested_by::text), '') FROM org_export WHERE org_id = $1", r.b.ID))
}

// TestPurgeLastStepFails: an error in the last transaction leaves the organization, its
// members and all accounts, and says nothing of a purge that is over.
func TestPurgeLastStepFails(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	accounts := r.purger.deps.DeleteAccounts
	r.purger.deps.DeleteAccounts = func(ctx context.Context, tx pgx.Tx, users []uuid.UUID) (int, error) {
		n, err := accounts(ctx, tx, users)
		assert.NoError(t, err)
		assert.Equal(t, 3, n)
		var timeout string
		assert.NoError(t, tx.QueryRow(ctx, "SELECT current_setting('statement_timeout')").Scan(&timeout))
		assert.Equal(t, "30s", timeout, "only the deletion of the organization has longer")
		return 0, errors.New("broken")
	}
	users := one[int](t, r.rig, "SELECT count(*) FROM users")
	require.False(t, r.run(t))
	assert.Equal(t, []string{blocked + "error"}, r.events(t))
	assert.Equal(t, users, one[int](t, r.rig, "SELECT count(*) FROM users"))
	assert.Equal(t, 3, r.rig.named(t, r.a.ID)["membership"])
	r.purger.deps.DeleteAccounts = accounts
	require.False(t, r.run(t))
	r.requirePurged(t)
}

// TestPurgeLeavesNoRow: a row that the last statement does not reach stops the purge
// there, with the organization still to see: no foreign key deletes it and somebody added
// it after the step for the rows.
func TestPurgeLeavesNoRow(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.migrate(t, "CREATE TABLE mod_late (org_id uuid NOT NULL); SELECT werbot_org_rls('mod_late')")
	r.holds = func(look int) ([]recordings.Window, error) {
		if look == 9 { // before the second look at the objects
			r.exec(t, "INSERT INTO mod_late VALUES ($1)", r.a.ID)
		}
		return nil, nil
	}
	require.False(t, r.run(t))
	require.False(t, r.gone(t))
	assert.Equal(t, []string{blocked + "tables"}, r.events(t))
	assert.Contains(t, r.log.String(), "rows of the organization stay in mod_late")
	require.False(t, r.run(t))
	r.requirePurged(t)
}

// TestPurgeSkippedRows: a trigger of the operator that keeps a row without a word, in a table
// or that of the organization itself, stops the purge at its end: the event names the
// reason once, the log the table, and nothing says that the organization is purged.
func TestPurgeSkippedRows(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"team", "org_key", "audit_event", "membership", "organization"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			others := r.others(t)
			r.migrate(t, `CREATE FUNCTION mod_skip() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
				CREATE TRIGGER mod_skip BEFORE DELETE ON `+table+` FOR EACH ROW EXECUTE FUNCTION mod_skip()`)
			for range 2 {
				require.False(t, r.run(t))
				require.False(t, r.gone(t))
			}
			assert.Equal(t, []string{blocked + "tables"}, r.events(t))
			assert.Regexp(t, "(stay in .*|keeps the row of the )"+table, r.log.String())
			assert.Equal(t, others, r.others(t))
			assert.Equal(t, 3, one[int](t, r.rig, "SELECT count(*) FROM users WHERE id IN ($1, $2, $3)", r.a.Owner, r.a.Admin, r.a.Member))
			r.migrate(t, "DROP TRIGGER mod_skip ON "+table)
			require.False(t, r.run(t))
			r.requirePurged(t)
			assert.Equal(t, others, r.others(t))
		})
	}
}

// TestPurgeRefusedRows: rows that a trigger keeps while their organization is there go with
// it, however long that takes: the last statement does not have the statement_timeout of
// the others.
func TestPurgeRefusedRows(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.migrate(t, strings.ReplaceAll(refusing, "%s", "BEFORE"))
	for _, org := range []uuid.UUID{r.a.ID, r.b.ID} {
		r.exec(t, "INSERT INTO mod_plan VALUES ($1, $1)", org)
		r.exec(t, "INSERT INTO mod_link VALUES ($1)", org)
		r.exec(t, "INSERT INTO mod_signed VALUES ($1, $1, $1)", org)
	}
	r.migrate(t, `CREATE FUNCTION mod_slow() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(2); RETURN OLD; END $$;
		CREATE TRIGGER werbot_slow BEFORE DELETE ON mod_plan FOR EACH ROW EXECUTE FUNCTION mod_slow()`)
	cfg := r.pool.Config()
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "1500ms"
	r.purger.pool = poolOf(t, cfg)
	require.False(t, r.run(t))
	r.requirePurged(t)
	assert.Equal(t, 1, r.rig.named(t, r.b.ID)["mod_signed"])
}

// TestPurgeLastStepExcludesOthers: whoever adds something to A during the last step, such as a
// legal hold, waits for it and finds no organization.
func TestPurgeLastStepExcludesOthers(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	late := make(chan error, 1)
	accounts := r.purger.deps.DeleteAccounts
	r.purger.deps.DeleteAccounts = func(ctx context.Context, tx pgx.Tx, users []uuid.UUID) (int, error) {
		go func() {
			late <- dbx.InOrg(t.Context(), r.pool, r.a.ID, uuid.Nil, func(tx pgx.Tx) error {
				_, err := tx.Exec(t.Context(), "INSERT INTO team (org_id, name) VALUES ($1, 'late')", r.a.ID)
				return err
			})
		}()
		r.waitLock(t, 1)
		return accounts(ctx, tx, users)
	}
	require.False(t, r.run(t))
	r.requirePurged(t)
	require.Error(t, <-late)
}

// TestPurgeJob: the job purges organizations after old exports. A storage that hangs or
// fails with these costs the organizations neither their turn nor the other way round, and
// a purge that needs more time gets it within a minute.
func TestPurgeJob(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	w := &purgeWorker{exports: &oldExports{pool: r.pool, stores: r.stores, logger: r.purger.logger}, exportsTurn: 200 * time.Millisecond, orgs: r.purger}
	old := one[string](t, r.rig, "UPDATE org_export SET expires_at = now() WHERE org_id = $1 AND status = 'ready' RETURNING org_id::text", r.b.ID)
	var hung bool
	r.fake.Intercept = func(_ http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.RawQuery, old) {
			hung = true
			<-req.Context().Done()
			return true
		}
		return false
	}
	require.ErrorIs(t, w.Work(t.Context(), &river.Job[PurgeArgs]{}), context.DeadlineExceeded)
	assert.True(t, hung)
	r.requirePurged(t)
	r.fake.Intercept = nil

	r.due(t, r.b)
	r.exec(t, "UPDATE users SET instance_admin = id = $1", dbtest.NewTenant(t, r.pool, "c").Owner)
	r.job(t, r.b, "running")
	var again *river.JobSnoozeError
	require.ErrorAs(t, w.Work(t.Context(), &river.Job[PurgeArgs]{}), &again)
	assert.Equal(t, time.Minute, again.Duration)
	assert.Equal(t, "expired", one[string](t, r.rig, "SELECT coalesce(max(status), 'expired') FROM org_export WHERE org_id = $1", r.b.ID))
	r.exec(t, "DELETE FROM river_job")
	require.NoError(t, w.Work(t.Context(), &river.Job[PurgeArgs]{}))
	assert.Zero(t, one[int](t, r.rig, "SELECT count(*) FROM organization WHERE id = $1", r.b.ID))
}

// TestPurgeTurns: a run begins no organization without the time for a whole turn, and
// comes back for it soon.
func TestPurgeTurns(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	ctx, cancel := context.WithTimeout(t.Context(), orgTurn-time.Second)
	defer cancel()
	more, err := r.purger.Run(ctx)
	require.NoError(t, err)
	assert.True(t, more)
	assert.False(t, r.begun(t))
	assert.Greater(t, purgeTimeout, exportsTurn+orgTurn+recordWait)

	// The turn ends while the storage still answers: soon again only when something went.
	r.purger.orgTurn = 2 * time.Second
	r.fake.Intercept = func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodPost {
			<-req.Context().Done()
			return true
		}
		return false
	}
	require.False(t, r.run(t))
	assert.Equal(t, []string{blocked + "storage"}, r.events(t))
}
