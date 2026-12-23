package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/sdk"
)

// purgeStand is a server with a module that has a purge hook and a legal hold. Both
// organizations have a row in every table and objects in both places of the file
// store; the purge of A is due.
type purgeStand struct {
	storageRig
	a, b    dbtest.Tenant
	hold    *holdAll
	hookErr error
	hooked  []uuid.UUID
}

func newPurgeStand(t *testing.T) *purgeStand {
	t.Helper()
	r := &purgeStand{storageRig: storageRig{stage4: newStage4(t, slog.New(slog.DiscardHandler))}, hold: &holdAll{}}
	r.a, r.b = dbtest.NewFullTenant(t, r.pool, "a"), dbtest.NewFullTenant(t, r.pool, "b")
	mod := sdk.Module{Name: "purging", Features: []sdk.Feature{sdk.FeatureWORM}, Init: func(_ context.Context, h sdk.Host) error {
		h.AddRecordingLock(r.hold)
		h.OnOrgPurge(func(_ context.Context, org uuid.UUID) (map[string]any, error) {
			r.hooked = append(r.hooked, org)
			return map[string]any{"accounts": 2}, r.hookErr
		})
		return nil
	}}
	_, err := initModules(t.Context(), http.NewServeMux(), r.pool, r.d, []sdk.Module{mod}, &subscriptions{}, metrics.NewRegistry(), 0,
		safehttp.Allow{}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	r.exec(t, "UPDATE users SET instance_admin = id = $1", r.b.Owner)
	r.exec(t, "DELETE FROM org_key")
	for _, tn := range []dbtest.Tenant{r.a, r.b} {
		_, _, err := r.d.Keys.Seal(t.Context(), tn.ID, nil)
		require.NoError(t, err)
		for enc := range int16(2) {
			b, err := r.d.Stores.Bucket(t.Context(), tn.ID, "fs", enc)
			require.NoError(t, err)
			_, err = b.PutObject(t.Context(), r.key(tn), strings.NewReader(fmt.Sprint(tn.Name, enc)))
			require.NoError(t, err)
		}
		r.exec(t, `INSERT INTO river_job (kind, queue, state, args, max_attempts) VALUES ('test', 'nobody', 'available', jsonb_build_object('org_id', $1::text), 5)`, tn.ID.String())
	}
	r.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() WHERE id = $1", r.a.ID)
	// The jobs that every server starts with leave the rows of B alone then.
	r.exec(t, "UPDATE audit_sink SET enabled = false")
	r.exec(t, "UPDATE ssh_host SET cert_expires_at = now() + interval '1 year'")
	r.work(t)
	return r
}

func (r *purgeStand) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := r.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err, sql)
}

func (r *purgeStand) key(tn dbtest.Tenant) string {
	return tn.ID.String() + "/" + tn.Session.String() + "/000000"
}

// objects are what the file store has of tn.
func (r *purgeStand) objects(t *testing.T, tn dbtest.Tenant) (out []string) {
	t.Helper()
	for enc := range int16(2) {
		b, err := r.d.Stores.Bucket(t.Context(), tn.ID, "fs", enc)
		require.NoError(t, err)
		if rc, err := b.GetObject(t.Context(), r.key(tn)); err == nil {
			require.NoError(t, rc.Close())
			out = append(out, fmt.Sprint(enc))
		}
	}
	return out
}

// rows are the rows of all tables that have none of names, as text, by table. What the
// server does meanwhile for itself is left out: its jobs, and the usage of the installation.
func (r *purgeStand) rows(t *testing.T, names ...uuid.UUID) map[string][]string {
	t.Helper()
	tables, err := r.sys.Query(t.Context(), `SELECT relname::text FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p')
		AND NOT relispartition AND relname NOT IN ('river_leader', 'river_queue', 'river_client', 'river_client_queue', 'river_job', 'installation')`)
	require.NoError(t, err)
	found, err := pgx.CollectRows(tables, pgx.RowTo[string])
	require.NoError(t, err)
	out := map[string][]string{}
	for _, table := range found {
		rows, err := r.sys.Query(t.Context(), "SELECT x::text FROM "+pgx.Identifier{table}.Sanitize()+" x ORDER BY 1")
		require.NoError(t, err)
		all, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		out[table] = slices.DeleteFunc(all, func(row string) bool {
			return slices.ContainsFunc(names, func(id uuid.UUID) bool { return strings.Contains(row, id.String()) })
		})
	}
	return out
}

func (r *purgeStand) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), sql, args...).Scan(&n))
	return n
}

// journal are the events about A that an instance admin reads.
func (r *purgeStand) journal(t *testing.T) (out []string) {
	t.Helper()
	events, _, err := r.d.Audit.ListInstanceEvents(t.Context(), principal.Principal{UserID: r.b.Owner, OrgID: r.b.ID, InstanceAdmin: true, Role: "owner"},
		audit.Filter{TargetID: r.a.ID.String()})
	require.NoError(t, err)
	for _, e := range events {
		out = append(out, e.Action)
	}
	return out
}

// TestPurgeOfServer: the job of the server purges A: its holds, the hook of a module without a
// grant, the storage, the key and the accounts are those of the server. The
// neighbour is as before, row by row, with its objects, its key and its accounts,
// and so is whoever belongs to both or manages the installation.
func TestPurgeOfServer(t *testing.T) {
	t.Parallel()
	r := newPurgeStand(t)
	r.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", r.b.ID, r.a.Member)
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.a.Admin)
	// What belongs to A or to nobody but its owner.
	of := []uuid.UUID{r.a.ID, r.a.Owner}
	before := r.rows(t, of...)
	sealed, keyID, err := r.d.Keys.Seal(t.Context(), r.b.ID, []byte("secret"))
	require.NoError(t, err)

	r.hold.org = r.a.ID
	r.job(t, orglife.PurgeArgs{})
	assert.Equal(t, []string{"organization.purge_blocked"}, r.journal(t))
	assert.Empty(t, r.hooked)
	assert.Equal(t, before, r.rows(t, of...))
	r.hold.org, r.hookErr = uuid.Nil, errors.New("broken")
	r.exec(t, "UPDATE organization SET purge_after = now() WHERE id = $1", r.a.ID)
	r.job(t, orglife.PurgeArgs{})
	assert.Equal(t, []uuid.UUID{r.a.ID}, r.hooked)
	assert.Equal(t, []string{"0", "1"}, r.objects(t, r.a))

	r.hookErr = nil
	r.job(t, orglife.PurgeArgs{})
	assert.Zero(t, r.count(t, "SELECT count(*) FROM organization WHERE id = $1", r.a.ID))
	assert.Equal(t, 1, r.count(t, `SELECT count(*) FROM audit_event WHERE action = 'organization.purged' AND data->'modules_left' = '{"purging": {"accounts": 2}}'`))
	assert.Equal(t, []string{"organization.purged", "organization.purge_blocked", "organization.purge_blocked"}, r.journal(t))
	assert.Empty(t, r.objects(t, r.a))
	assert.Equal(t, []string{"0", "1"}, r.objects(t, r.b))
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM river_job WHERE kind = 'test'"))
	assert.Zero(t, r.count(t, "SELECT count(*) FROM users WHERE id = $1", r.a.Owner))
	assert.Equal(t, 2, r.count(t, "SELECT count(*) FROM users WHERE id IN ($1, $2)", r.a.Admin, r.a.Member))
	assert.Equal(t, before, r.rows(t, of...))
	for table, rows := range r.rows(t) {
		for _, row := range rows {
			if table != "audit_event" || !strings.Contains(row, ",organization.purge") {
				assert.NotContains(t, row, r.a.ID.String(), table)
			}
		}
	}
	plain, err := r.d.Keys.Open(t.Context(), r.b.ID, sealed, keyID)
	require.NoError(t, err)
	assert.Equal(t, "secret", string(plain))
}

// TestOrgStateForgetsOwnBucket: when the state of an organization changes, every
// replica drops the data key and its client of the own bucket, which has the secret:
// the limit of its uploads ends with it. Those of B stay.
func TestOrgStateForgetsOwnBucket(t *testing.T) {
	t.Parallel()
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a, b := dbtest.Org(t, s.pool), dbtest.Org(t, s.pool)
	sealed, keyIDs := map[uuid.UUID][]byte{}, map[uuid.UUID]string{}
	for _, org := range []uuid.UUID{a, b} {
		_, err := s.sys.Exec(t.Context(), `INSERT INTO org_storage (org_id, endpoint, bucket, access_key, secret_ciphertext, secret_key_id, verified_at)
			VALUES ($1, 'https://s3.example.test', 'bucket', 'AK', '\x01', 'org:00000000', now())`, org)
		require.NoError(t, err)
		_, err = s.d.Stores.Current(t.Context(), org)
		require.NoError(t, err)
		sealed[org], keyIDs[org], err = s.d.Keys.Seal(t.Context(), org, []byte("secret"))
		require.NoError(t, err)
		for range 4 {
			_, err := s.d.Stores.Acquire(t.Context(), org)
			require.NoError(t, err)
		}
	}
	_, err := s.sys.Exec(t.Context(), "DELETE FROM org_key")
	require.NoError(t, err)
	orgStateChanged(orgReplica{s.d.Keys, s.d.Stores}, slog.New(slog.DiscardHandler))(a.String())
	_, err = s.d.Stores.Acquire(t.Context(), a)
	require.NoError(t, err)
	_, err = s.d.Stores.Acquire(t.Context(), b)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	_, err = s.d.Keys.Open(t.Context(), a, sealed[a], keyIDs[a])
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	_, err = s.d.Keys.Open(t.Context(), b, sealed[b], keyIDs[b])
	require.NoError(t, err)
}
