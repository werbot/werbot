package orglife

import (
	"cmp"
	"context"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// purgerRig is two organizations with a row in every table, a data key of their own
// and objects in both places of the bucket of the installation. The purge of A is due.
// The owner of B is the instance admin.
type purgerRig struct {
	*rig
	fake   *fakes3.Server
	ownBkt *ownFake
	stores *Stores
	log    *syncLog
	purger *Purger

	holds func(look int) ([]recordings.Window, error) // look counts from 1; nil: none
	looks int
	hooks []purgeTestHook
	named []uuid.UUID // the accounts of the last call of DeleteAccounts
}

type purgeTestHook struct {
	module string
	do     func(ctx context.Context, org uuid.UUID) error
	named  func() map[string]any // what it leaves; nil: the number of the look, under that of the hook
	limit  time.Duration         // of a call; 0: HookTimeout. Only a hook that hangs has a short one
}

func newPurgerRig(t *testing.T) *purgerRig {
	t.Helper()
	r := &purgerRig{rig: newRowsRig(t), fake: fakes3.New(t), ownBkt: newOwnFake(t), log: &syncLog{}}
	r.box = newBox(t, 1)
	r.stores = r.replica(t, "s3")
	r.purger = r.newPurger(r.stores)
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.b.Owner)
	r.exec(t, "DELETE FROM org_key")
	r.exec(t, "DELETE FROM org_storage")
	r.exec(t, "UPDATE recording SET store = 's3'")
	r.exec(t, "UPDATE org_export SET store = 's3'")
	for _, tn := range []dbtest.Tenant{r.a, r.b} {
		_, _, err := r.stores.keys.Seal(t.Context(), tn.ID, nil)
		require.NoError(t, err)
		for _, key := range purgeKeys(tn) {
			for _, version := range []string{"old ", "new "} {
				r.put(t, key, version+tn.Name)
			}
		}
		r.job(t, tn, "available")
	}
	r.due(t, r.a)
	return r
}

// purgeKeys are the keys of a sealed chunk, a chunk of v1.2.0 and an export of tn.
func purgeKeys(tn dbtest.Tenant) []string {
	org, session := tn.ID.String(), tn.Session.String()
	return []string{sealedPrefix + org + "/" + session + "/000000", org + "/" + session + "/000000",
		sealedPrefix + org + "/exports/" + tn.Export.String() + "/export.tar.gz"}
}

// replica is the Stores of a server whose installation has the bucket as kind.
func (r *purgerRig) replica(t *testing.T, kind string) *Stores {
	t.Helper()
	s3, err := recstore.NewS3(t.Context(), config.RecordingsS3{Endpoint: r.fake.URL, Bucket: fakes3.Bucket, Region: "us-east-1",
		AccessKey: "AKTEST", SecretKey: testSecret}, nil, nil)
	require.NoError(t, err)
	return NewStores(r.keys(t, r.box), s3, kind, r.ownBkt.client, func(context.Context, uuid.UUID) error { return nil })
}

func (r *purgerRig) newPurger(stores *Stores) *Purger {
	var p *Purger
	p = NewPurger(r.pool, stores, PurgeDeps{
		Holds: func(context.Context) ([]recordings.Window, error) {
			r.looks++
			if r.holds == nil {
				return nil, nil
			}
			return r.holds(r.looks)
		},
		Hooks: func() iter.Seq2[string, PurgeHook] {
			return func(yield func(string, PurgeHook) bool) {
				for i, h := range r.hooks {
					p.hookTimeout = cmp.Or(h.limit, HookTimeout)
					if !yield(h.module, func(ctx context.Context, org uuid.UUID) (map[string]any, error) {
						err := h.do(ctx, org)
						if h.named != nil {
							return h.named(), err
						}
						return map[string]any{strconv.Itoa(i): r.looks}, err // another answer in each run
					}) {
						return
					}
				}
			}
		},
		// internal/identity tests the real one.
		DeleteAccounts: func(ctx context.Context, tx pgx.Tx, users []uuid.UUID) (int, error) {
			r.named = users
			tag, err := tx.Exec(ctx, "DELETE FROM users u WHERE id = ANY($1) AND NOT EXISTS (SELECT 1 FROM membership WHERE user_id = u.id)", users)
			return int(tag.RowsAffected()), err
		},
	}, slog.New(slog.NewTextHandler(r.log, nil)))
	return p
}

// put stores an object without the client of the server.
func (r *purgerRig) put(t *testing.T, key, body string) {
	t.Helper()
	_, err := r.stores.install.PutObject(t.Context(), key, strings.NewReader(body))
	require.NoError(t, err)
}

// job adds a job of tn.
func (r *purgerRig) job(t *testing.T, tn dbtest.Tenant, state string) {
	t.Helper()
	r.exec(t, `INSERT INTO river_job (kind, queue, state, args, max_attempts, finalized_at) VALUES ('test', 'default', $1::text::river_job_state,
		jsonb_build_object('org_id', $2::text), 5, CASE WHEN $1 IN ('completed', 'cancelled', 'discarded') THEN now() END)`, state, tn.ID.String())
}

func (r *purgerRig) jobs(t *testing.T, tn dbtest.Tenant) int {
	t.Helper()
	return one[int](t, r.rig, "SELECT count(*) FROM river_job WHERE args->>'org_id' = $1", tn.ID.String())
}

// due makes the date of the purge of tn come.
func (r *purgerRig) due(t *testing.T, tn dbtest.Tenant) {
	t.Helper()
	r.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() - interval '1 minute' WHERE id = $1", tn.ID)
}

// run is one run, which has to work.
func (r *purgerRig) run(t *testing.T) (more bool) {
	t.Helper()
	more, err := r.purger.Run(t.Context())
	require.NoError(t, err)
	return more
}

// begun reports whether the purge of A has begun; false also when it is over.
func (r *purgerRig) begun(t *testing.T) bool {
	t.Helper()
	return one[bool](t, r.rig, "SELECT EXISTS (SELECT 1 FROM organization WHERE id = $1 AND purge_started_at IS NOT NULL)", r.a.ID)
}

func (r *purgerRig) gone(t *testing.T) bool {
	t.Helper()
	return one[int](t, r.rig, "SELECT count(*) FROM organization WHERE id = $1", r.a.ID) == 0
}

// events are the events of the installation about A since the last call, with the
// reason or the module.
func (r *purgerRig) events(t *testing.T) (out []string) {
	t.Helper()
	out = one[[]string](t, r.rig, `SELECT coalesce(array_agg(concat_ws(' ', action, coalesce(data->>'reason', data->>'module')) ORDER BY id), '{}')
		FROM audit_event WHERE org_id IS NULL AND target_type = 'organization' AND target_id = $1`, r.a.ID.String())
	r.exec(t, "DELETE FROM audit_event WHERE org_id IS NULL AND target_id = $1", r.a.ID.String())
	return out
}

// left is how long the purge of A waits, in whole hours; 0 when it is due.
func (r *purgerRig) left(t *testing.T) int {
	t.Helper()
	return one[int](t, r.rig, "SELECT greatest(round(extract(epoch FROM purge_after - now()) / 3600), 0)::int FROM organization WHERE id = $1", r.a.ID)
}

// abandon gives up what A has in the former storage store.
func (r *purgerRig) abandon(t *testing.T, store string) {
	t.Helper()
	r.exec(t, `UPDATE organization SET purge_report = purge_report || jsonb_build_object('left', jsonb_build_object($2::text,
		jsonb_build_object('by', $3::text, 'at', now()))) WHERE id = $1`, r.a.ID, store, r.b.Owner.String())
}

// fails lets d pass while the purge of A is tried every day and waits.
func (r *purgerRig) fails(t *testing.T, d time.Duration) {
	t.Helper()
	for ; d > day; d -= day {
		r.later(t, day)
		require.False(t, r.run(t))
		require.False(t, r.gone(t))
	}
	r.later(t, d)
}

// later moves the dates of A as if d had passed.
func (r *purgerRig) later(t *testing.T, d time.Duration) {
	t.Helper()
	r.exec(t, `UPDATE organization SET purge_after = purge_after - $2::interval, purge_started_at = purge_started_at - $2::interval,
		purge_report = purge_report || jsonb_build_object(
			'told', (SELECT coalesce(jsonb_object_agg(key, value::timestamptz - $2::interval), '{}') FROM jsonb_each_text(purge_report->'told')),
			'hooks_failing', (SELECT coalesce(jsonb_object_agg(key, jsonb_build_object('since', (value->>'since')::timestamptz - $2::interval,
				'last', (value->>'last')::timestamptz - $2::interval)), '{}') FROM jsonb_each(nullif(purge_report->'hooks_failing', 'null'))))
		WHERE id = $1`, r.a.ID, d)
}

// whole is the state of the database and of the bucket but for what is of A: rows
// that name A or one of its members, and objects.
type whole struct {
	rows    map[string][]string
	objects map[string]string
}

func (r *purgerRig) others(t *testing.T) (w whole) {
	t.Helper()
	w.rows, w.objects = map[string][]string{}, map[string]string{}
	for table, text := range r.unnamed(t, r.a.ID.String()) {
		w.rows[table] = slices.DeleteFunc(strings.Split(text, "\n"), func(row string) bool {
			return row == "" || slices.ContainsFunc([]uuid.UUID{r.a.Owner, r.a.Admin, r.a.Member},
				func(user uuid.UUID) bool { return strings.Contains(row, user.String()) })
		})
	}
	for _, key := range purgeKeys(r.b) {
		if v := r.fake.Find(key, ""); v != nil {
			w.objects[key] = string(v.Body)
		}
	}
	w.objects["versions"] = strconv.Itoa(r.fake.Count("") - r.ofA())
	return w
}

// ofA counts the versions of A in the bucket of the installation.
func (r *purgerRig) ofA() int {
	return r.fake.Count(r.a.ID.String()+"/") + r.fake.Count(sealedPrefix+r.a.ID.String()+"/")
}

// requireUntouched checks that nothing of A went.
func (r *purgerRig) requireUntouched(t *testing.T, before map[string]int, why string) {
	t.Helper()
	require.False(t, r.begun(t), why)
	require.Equal(t, before, r.rig.named(t, r.a.ID), why)
	require.Equal(t, 6, r.ofA(), why)
	require.Equal(t, 1, r.jobs(t, r.a), why)
}

// requirePurged checks that A is gone, with its members, and says so once.
func (r *purgerRig) requirePurged(t *testing.T) {
	t.Helper()
	require.True(t, r.gone(t), r.log.String())
	assert.Empty(t, r.rig.named(t, r.a.ID))
	assert.Zero(t, r.ofA())
	assert.Zero(t, r.jobs(t, r.a))
	for table, text := range r.unnamed(t, "") {
		for row := range strings.Lines(text) {
			if table == "audit_event" && strings.Contains(row, ",organization.pur") {
				continue
			}
			assert.NotContains(t, row, r.a.ID.String(), table)
		}
	}
	assert.Equal(t, 1, one[int](t, r.rig, "SELECT count(*) FROM audit_event WHERE action = 'organization.purged' AND org_id IS NULL AND target_id = $1",
		r.a.ID.String()))
}

// purged is the data of organization.purged.
func (r *purgerRig) purged(t *testing.T) (data map[string]any) {
	t.Helper()
	data = one[map[string]any](t, r.rig, "SELECT data FROM audit_event WHERE action = 'organization.purged' AND target_id = $1", r.a.ID.String())
	require.ElementsMatch(t, []string{"org_id", "name", "deleted_by", "deleted_at", "rows", "objects", "objects_locked", "accounts", "hooks_failed", "left", "modules_left", "modules_left_complete"}, slices.Collect(maps.Keys(data)))
	return data
}

func poolOf(t *testing.T, cfg *pgxpool.Config) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}
