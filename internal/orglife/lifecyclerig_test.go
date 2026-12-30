package orglife

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

// lifeRig is a storesRig whose owner of B is the instance admin, so A can be
// deleted. Its sign-out ends the browser sessions only: internal/identity tests
// the real one.
type lifeRig struct {
	*storesRig
	life  *Lifecycle
	admin principal.Principal
	log   *syncLog
	holds func(look int) ([]recordings.Window, error) // look counts from 1; nil: none
	looks int
	// signOutErr is the answer of the sign-out, after its work.
	signOutErr error
	support    *supportCalls
}

// supportCalls is a Support that records its calls. internal/supportaccess tests the
// real one.
type supportCalls struct {
	mu    sync.Mutex // two operations can meet
	calls []string
	on    func(tx pgx.Tx, call string) error // nil: nothing
}

func (s *supportCalls) called(tx pgx.Tx, call string, org uuid.UUID) error {
	s.mu.Lock()
	s.calls = append(s.calls, call+" "+org.String())
	s.mu.Unlock()
	if s.on == nil {
		return nil
	}
	return s.on(tx, call)
}

func (s *supportCalls) LockRequesters(_ context.Context, tx pgx.Tx, org uuid.UUID) error {
	return s.called(tx, "lock", org)
}

func (s *supportCalls) OrgDeleted(_ context.Context, tx pgx.Tx, org uuid.UUID) error {
	return s.called(tx, "end", org)
}

func (s *supportCalls) LockEntrants(_ context.Context, tx pgx.Tx, org uuid.UUID) error {
	return s.called(tx, "lock entrants", org)
}

func (s *supportCalls) OrgBlocked(_ context.Context, tx pgx.Tx, org uuid.UUID) (pgx.Tx, error) {
	return tx, s.called(tx, "leave children", org)
}

func (s *supportCalls) OrgDetached(_ context.Context, tx pgx.Tx, org uuid.UUID) error {
	return s.called(tx, "detach", org)
}

func newLifeRig(t *testing.T) *lifeRig {
	t.Helper()
	r := &lifeRig{storesRig: newStoresRig(t), log: &syncLog{}, support: &supportCalls{}}
	r.life = r.lifecycle(r.stores)
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.b.Owner)
	r.admin = principal.Principal{OrgID: r.b.ID, UserID: r.b.Owner, Role: principal.RoleOwner, InstanceAdmin: true}
	r.signIn(t, r.a)
	r.signIn(t, r.b)
	return r
}

// signIn opens a session of the member of tn.
func (r *lifeRig) signIn(t *testing.T, tn dbtest.Tenant) {
	t.Helper()
	r.exec(t, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at, idp_bound)
		VALUES (uuid_send(gen_random_uuid()), $1, $2, now() + interval '1 hour', false)`, tn.Member, tn.ID)
}

func (r *lifeRig) lifecycle(stores *Stores) *Lifecycle {
	return NewLifecycle(r.pool, stores, func(context.Context) ([]recordings.Window, error) {
		r.looks++
		if r.holds == nil {
			return nil, nil
		}
		return r.holds(r.looks)
	}, func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
		_, err := tx.Exec(ctx, "DELETE FROM user_session WHERE org_id = $1", orgID)
		if err == nil {
			err = r.signOutErr
		}
		return err
	}, r.support, slog.New(slog.NewTextHandler(r.log, nil)))
}

func ownerOf(tn dbtest.Tenant) principal.Principal {
	return principal.Principal{OrgID: tn.ID, UserID: tn.Owner, Role: principal.RoleOwner}
}

// row is what a change of the state changes of org: the state, who deleted it, the
// sessions left and the last events of both journals.
func (r *lifeRig) row(t *testing.T, org uuid.UUID) string {
	t.Helper()
	return one[string](t, r.rig, `SELECT concat_ws(' | ', state, purge_after IS NOT NULL, deleted_by, purge_started_at IS NOT NULL,
		(SELECT count(*) FROM user_session WHERE org_id = $1),
		(SELECT string_agg(action, ',' ORDER BY id) FROM audit_event WHERE org_id = $1 AND action LIKE 'organization.%'),
		(SELECT string_agg(action, ',' ORDER BY id) FROM audit_event WHERE org_id IS NULL AND data->>'org_id' = $1::uuid::text))
		FROM organization WHERE id = $1`, org)
}

// event is the newest event action, with its data but for the date.
func (r *lifeRig) event(t *testing.T, action string) string {
	t.Helper()
	return one[string](t, r.rig, `SELECT concat_ws(' ', actor_kind, actor_user_id, target_type, target_id, data - 'purge_after', data ? 'purge_after')
		FROM audit_event WHERE action = $1 ORDER BY id DESC LIMIT 1`, action)
}

// pending makes org one that waits for its purge, deleted by user.
func (r *lifeRig) pending(t *testing.T, org uuid.UUID, user *uuid.UUID) {
	t.Helper()
	r.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '30 days', deleted_by = $2 WHERE id = $1", org, user)
}

// notified runs do and returns the notifications of the three channels it sent.
func (r *lifeRig) notified(t *testing.T, do func()) (got []string) {
	t.Helper()
	cfg := dbtest.LoginPool(t, r.pool).Config().ConnConfig.Copy()
	cfg.OnNotification = func(_ *pgconn.PgConn, n *pgconn.Notification) { got = append(got, n.Channel+" "+n.Payload) }
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer func() { assert.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) }()
	for _, channel := range []string{pgnotify.OrgChanged, pgnotify.OrgStateChanged, pgnotify.OrgPlanChanged} {
		_, err := conn.Exec(t.Context(), "LISTEN "+channel)
		require.NoError(t, err)
	}
	do()
	_, err = conn.Exec(t.Context(), "SELECT 1") // brings what was sent before
	require.NoError(t, err)
	return got
}

// waitLock waits until n sessions of the database wait for a lock.
func (r *rig) waitLock(t *testing.T, n int) {
	t.Helper()
	login := dbtest.LoginPool(t, r.pool)
	require.Eventually(t, func() bool {
		var got int
		err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&got)
		return err == nil && got == n
	}, 20*time.Second, 20*time.Millisecond)
}
