package orglife

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertest"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/principal"
)

// idlePlan is a plan of an organization; the zero value is Free and stays so.
type idlePlan struct {
	paid               bool
	unknown, outOfDate error
}

func (p idlePlan) Free() bool       { return !p.paid }
func (p idlePlan) Confirmed() error { return p.outOfDate }

// letter is one that the mail server of the test was asked to take.
type letter struct{ to, until string }

// idleRig is a cloud whose organizations are on Free. A and B are in use. Time passes with
// later, and a River client that is not started keeps the letters for deliver.
type idleRig struct {
	*lifeRig
	idle    *Idle
	client  *river.Client[pgx.Tx]
	mails   *dbtest.Mails
	cloud   bool
	plans   map[uuid.UUID]idlePlan
	asked   int                    // questions about a plan
	refuse  func(to string) error  // the answer of the mail server; nil: it takes all
	letters map[uuid.UUID][]letter // accepted, by organization
}

func newIdleRig(t *testing.T) *idleRig {
	t.Helper()
	r := &idleRig{lifeRig: newLifeRig(t), mails: &dbtest.Mails{}, cloud: true, plans: map[uuid.UUID]idlePlan{}, letters: map[uuid.UUID][]letter{}}
	r.exec(t, "SELECT werbot_month_partitions('audit_event', now() - interval '400 days', now())")
	logger := slog.New(slog.NewTextHandler(r.log, nil))
	r.idle = NewIdle(r.life, IdleDeps{
		Cloud: func() bool { return r.cloud },
		Plan: func(_ context.Context, org uuid.UUID) (IdlePlan, error) {
			r.asked++
			return r.plans[org], r.plans[org].unknown
		},
		Send: func(_ context.Context, to, template string, data map[string]string) error {
			require.Equal(t, "org_idle_notice", template)
			if r.refuse != nil {
				if err := r.refuse(to); err != nil {
					return err
				}
			}
			org := uuid.MustParse(data["org"])
			r.letters[org] = append(r.letters[org], letter{to, data["until"]})
			return nil
		},
		Emails: r.mails, WebURL: "https://werbot.example.test",
	}, logger)
	client, err := jobs.NewClient(r.pool, workersOf(r.idle), nil, logger)
	require.NoError(t, err)
	r.client = client
	return r
}

func workersOf(i *Idle) *river.Workers {
	workers := river.NewWorkers()
	RegisterIdle(workers, i)
	return workers
}

// org is an organization with its id as its name and an enabled owner, idle for d.
func (r *idleRig) org(t *testing.T, d time.Duration) (org, owner uuid.UUID) {
	t.Helper()
	org = dbtest.Org(t, r.pool)
	owner = dbtest.User(t, r.pool, org, principal.RoleOwner)
	r.exec(t, "UPDATE organization SET name = id::text, created_at = now() - $2::interval WHERE id = $1", org, d)
	return org, owner
}

// later lets d pass: all that the job looks at was d earlier.
func (r *idleRig) later(t *testing.T, d time.Duration) {
	t.Helper()
	for _, set := range []string{"organization SET created_at = created_at - $1::interval, purge_after = purge_after - $1::interval",
		"audit_event SET created_at = created_at - $1::interval", "user_session SET last_seen_at = last_seen_at - $1::interval",
		"cli_session SET last_used_at = last_used_at - $1::interval",
		"usage_daily SET day = (day - $1::interval)::date"} {
		r.exec(t, "UPDATE "+set, d)
	}
}

// run is one run of the job.
func (r *idleRig) run(t *testing.T) {
	t.Helper()
	require.NoError(t, r.idle.Run(rivertest.WorkContext(t.Context(), r.client)))
}

// counted is the first run and the day after it.
func (r *idleRig) counted(t *testing.T) {
	t.Helper()
	r.run(t)
	r.later(t, day)
}

// queued are the owners of org whose letter waits.
func (r *idleRig) queued(t *testing.T, org uuid.UUID) (owners []uuid.UUID) {
	t.Helper()
	rows, err := r.sys.Query(t.Context(), `SELECT (args->>'user_id')::uuid FROM river_job
		WHERE kind = 'orglife.idle_notice' AND finalized_at IS NULL AND args->>'org_id' = $1::uuid::text ORDER BY id`, org)
	require.NoError(t, err)
	owners, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	return owners
}

// deliver works the letter to owner as River does: a job that fails stays for another try.
func (r *idleRig) deliver(t *testing.T, org, owner uuid.UUID) error {
	t.Helper()
	require.Contains(t, r.queued(t, org), owner)
	err := r.idle.notice(t.Context(), IdleNoticeArgs{Org: org, User: owner})
	if err == nil {
		r.exec(t, "UPDATE river_job SET state = 'completed', finalized_at = now() WHERE args->>'org_id' = $1::uuid::text AND args->>'user_id' = $2::uuid::text", org, owner)
	}
	return err
}

// warned brings org so far that its next run deletes it.
func (r *idleRig) warned(t *testing.T, org, owner uuid.UUID) {
	t.Helper()
	r.run(t)
	require.NoError(t, r.deliver(t, org, owner))
	require.Equal(t, 1, r.events(t, org, "organization.idle_notice"))
	r.later(t, IdleNotice+day)
}

func (r *idleRig) state(t *testing.T, org uuid.UUID) string {
	t.Helper()
	return one[string](t, r.rig, "SELECT state FROM organization WHERE id = $1", org)
}

// events counts the events action of org; uuid.Nil: of the installation.
func (r *idleRig) events(t *testing.T, org uuid.UUID, action string) int {
	t.Helper()
	return one[int](t, r.rig, "SELECT count(*) FROM audit_event WHERE org_id IS NOT DISTINCT FROM nullif($1::uuid, '00000000-0000-0000-0000-000000000000') AND action = $2", org, action)
}

// journal writes action into the journal of org, or with uuid.Nil of the installation, about about.
func (r *idleRig) journal(t *testing.T, org, about uuid.UUID, action string) {
	t.Helper()
	r.exec(t, `INSERT INTO audit_event (org_id, actor_kind, action, target_type, target_id, data)
		VALUES (nullif($1::uuid, '00000000-0000-0000-0000-000000000000'), 'system', $2, 'organization', $3::uuid::text, jsonb_build_object('org_id', $3::uuid))`, org, action, about)
}

var errNoAnswer = errors.New("no answer")
