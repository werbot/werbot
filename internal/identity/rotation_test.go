package identity

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// rotationStand is a seeded organization with a service on its pool.
func rotationStand(t *testing.T) (*Service, *pgxpool.Pool, dbtest.Fixture) {
	t.Helper()
	svc, pool, _ := newTestService(t)
	return svc, pool, dbtest.Seed(t, pool)
}

// lastAudit returns the actor, target and data of the newest event of action in org.
func lastAudit(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, action string) (actor uuid.UUID, target, data string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT actor_user_id, target_type || ':' || target_id, data::text
		FROM audit_event WHERE org_id = $1 AND action = $2 ORDER BY id DESC LIMIT 1`, org, action).Scan(&actor, &target, &data))
	return actor, target, data
}

// shiftRotationStart moves the start of org's rotation of purpose back by interval.
func shiftRotationStart(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, purpose, interval string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), "UPDATE org_ca SET rotation_started_at = now() - $3::interval WHERE org_id = $1 AND purpose = $2",
		org, purpose, interval)
	require.NoError(t, err)
}

func TestStartRotation(t *testing.T) {
	svc, pool, f := rotationStand(t)
	ctx := context.Background()
	owner := f.Principal(f.OwnerID)
	target, host, err := svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)

	ca, err := svc.StartRotation(ctx, owner, CAPurposeHost, "")
	require.NoError(t, err)
	assert.Equal(t, CAPurposeHost, ca.Purpose)
	assert.Equal(t, "rotating", ca.RotationState)
	assert.Equal(t, 1, ca.Generation)
	assert.Equal(t, host[0], ca.PublicKey)
	assert.NotEmpty(t, ca.NextPublicKey)
	assert.NotEqual(t, ca.PublicKey, ca.NextPublicKey)
	require.NotNil(t, ca.RotationStartedAt)
	assert.WithinDuration(t, time.Now(), *ca.RotationStartedAt, time.Minute)

	keys, err := svc.HostCAPublicKeys(ctx, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, []string{host[0], ca.NextPublicKey}, keys)
	targetNow, _, err := svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, target, targetNow, "rotating the host CA leaves the target CA alone")

	actor, tgt, data := lastAudit(t, pool, f.OrgID, "ca.rotation.start")
	assert.Equal(t, f.OwnerID, actor)
	assert.Equal(t, "org_ca:host", tgt)
	assert.JSONEq(t, `{"purpose": "host", "generation": 1}`, data)

	_, err = svc.StartRotation(ctx, f.Principal(f.AdminID), CAPurposeHost, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "rotation already in progress")
	again, err := svc.HostCAPublicKeys(ctx, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, keys, again, "a refused start keeps the next key")

	_, err = svc.StartRotation(ctx, f.Principal(f.MemberID), CAPurposeTarget, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	_, err = svc.StartRotation(ctx, owner, "foo", "")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	targetNow, _, err = svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, target, targetNow, "refused starts change nothing")
}

// A renewal that commits while StartRotation waits for the CA row lock read
// the CA in standby: it holds only the old keys, so it stays pending. The
// rotation starts when the lock is held, not when its transaction began.
func TestStartRotationAfterLock(t *testing.T) {
	svc, pool, f := rotationStand(t)
	ctx := context.Background()
	_, _, err := svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)
	host := f.SSHHost(t, pool, 1, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour))

	hold, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(ctx) }()
	_, err = hold.Exec(ctx, "SELECT 1 FROM org_ca WHERE org_id = $1 AND purpose = 'host' FOR SHARE", f.OrgID)
	require.NoError(t, err)

	type result struct {
		ca  CA
		err error
	}
	done := make(chan result, 1)
	go func() {
		ca, err := svc.StartRotation(ctx, f.Principal(f.OwnerID), CAPurposeHost, "")
		done <- result{ca, err}
	}()
	login := dbtest.LoginPool(t, pool) // sees the wait events of the app connections
	require.Eventually(t, func() bool {
		var n int
		err := login.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
		return err == nil && n == 1
	}, 5*time.Second, 10*time.Millisecond, "StartRotation does not wait for the CA row lock")

	_, err = pool.Exec(ctx, "UPDATE ssh_host SET last_renewed_at = now() WHERE id = $1", host)
	require.NoError(t, err)
	require.NoError(t, hold.Commit(ctx))
	var res result
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StartRotation did not finish after the lock was released")
	}
	require.NoError(t, res.err)
	assert.Equal(t, 1, res.ca.HostsPending, "a renewal committed before the rotation took the lock stays pending")
}

// Rotation keeps connections working: a host renewed during a host CA
// rotation gets a next-generation certificate, a target certificate is still
// signed by the current key, and the finished rotation signs with the new key
// without evicting any cached signer.
func TestSignDuringRotation(t *testing.T) {
	s := newTargetStand(t, `{"login": "alice"}`)
	ctx := context.Background()
	owner := s.f.Principal(s.f.OwnerID)
	target, _, err := s.svc.CAKeys(ctx, s.f.OrgID)
	require.NoError(t, err)
	pub := newHostKey(t)

	hostCA, err := s.svc.StartRotation(ctx, owner, CAPurposeHost, "")
	require.NoError(t, err)
	cert, gen, err := s.svc.SignHostCert(ctx, s.f.OrgID, newHostKey(t), []string{"db1"}, 42)
	require.NoError(t, err)
	assert.Equal(t, 2, gen)
	assert.Equal(t, hostCA.NextPublicKey, authorizedLine(cert.SignatureKey))

	targetCA, err := s.svc.StartRotation(ctx, owner, CAPurposeTarget, "")
	require.NoError(t, err)
	tc, err := s.sign("alice", pub)
	require.NoError(t, err)
	assert.Equal(t, target[0], authorizedLine(tc.SignatureKey), "a rotating target CA signs with the current key")
	keys, _, err := s.svc.CAKeys(ctx, s.f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, []string{target[0], targetCA.NextPublicKey}, keys, "renewing hosts get both target keys")

	_, err = s.svc.FinishRotation(ctx, owner, CAPurposeTarget, true)
	require.NoError(t, err)
	tc, err = s.sign("alice", pub)
	require.NoError(t, err)
	assert.Equal(t, targetCA.NextPublicKey, authorizedLine(tc.SignatureKey), "the finished rotation signs with the new key")
}

func TestFinishRotation(t *testing.T) {
	svc, pool, f := rotationStand(t)
	ctx := context.Background()
	owner := f.Principal(f.OwnerID)
	now := time.Now()
	f.SSHHost(t, pool, 1, now.Add(-100*time.Hour), now.Add(20*24*time.Hour)) // renewed long before the rotation

	_, err := svc.FinishRotation(ctx, owner, CAPurposeHost, false)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "no rotation in progress")

	started, err := svc.StartRotation(ctx, owner, CAPurposeHost, "")
	require.NoError(t, err)
	assert.Equal(t, 1, started.HostsPending)
	_, err = svc.FinishRotation(ctx, owner, CAPurposeHost, false)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "1 hosts not renewed")
	shiftRotationStart(t, pool, f.OrgID, CAPurposeHost, "71 hours")
	_, err = svc.FinishRotation(ctx, owner, CAPurposeHost, false)
	require.ErrorContains(t, err, "1 hosts not renewed", "the grace period is 72 hours")
	_, err = svc.FinishRotation(ctx, f.Principal(f.MemberID), CAPurposeHost, true)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)

	shiftRotationStart(t, pool, f.OrgID, CAPurposeHost, "73 hours")
	ca, err := svc.FinishRotation(ctx, f.Principal(f.AdminID), CAPurposeHost, false)
	require.NoError(t, err)
	assert.Equal(t, CA{Purpose: CAPurposeHost, Generation: 2, PublicKey: started.NextPublicKey, RotationState: "standby"}, ca)
	keys, err := svc.HostCAPublicKeys(ctx, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, []string{started.NextPublicKey}, keys)
	cert, gen, err := svc.SignHostCert(ctx, f.OrgID, newHostKey(t), []string{"db1"}, 7)
	require.NoError(t, err)
	assert.Equal(t, 2, gen)
	assert.Equal(t, started.NextPublicKey, authorizedLine(cert.SignatureKey))
	actor, tgt, data := lastAudit(t, pool, f.OrgID, "ca.rotation.finish")
	assert.Equal(t, f.AdminID, actor)
	assert.Equal(t, "org_ca:host", tgt)
	assert.JSONEq(t, `{"purpose": "host", "generation": 2, "force": false, "hosts_pending": 1}`, data)

	_, err = svc.FinishRotation(ctx, owner, CAPurposeHost, false)
	require.ErrorContains(t, err, "no rotation in progress")

	// force finishes while hosts are pending, and the audit says how many
	g := dbtest.Seed(t, pool)
	g.SSHHost(t, pool, 1, now.Add(-time.Hour), now.Add(20*24*time.Hour))
	_, err = svc.StartRotation(ctx, g.Principal(g.OwnerID), CAPurposeTarget, "")
	require.NoError(t, err)
	ca, err = svc.FinishRotation(ctx, g.Principal(g.OwnerID), CAPurposeTarget, true)
	require.NoError(t, err)
	assert.Equal(t, 2, ca.Generation)
	_, _, data = lastAudit(t, pool, g.OrgID, "ca.rotation.finish")
	assert.JSONEq(t, `{"purpose": "target", "generation": 2, "force": true, "hosts_pending": 1}`, data)
}

func TestListCAs(t *testing.T) {
	svc, pool, f := rotationStand(t)
	ctx := context.Background()
	owner := f.Principal(f.OwnerID)
	owner.InstanceAdmin, owner.OrgState = true, orgstate.Active

	require.NoError(t, oauth.EnsureSigningKey(ctx, svc.pool, svc.cfg.Box)) // made at bootstrap
	cas, err := svc.ListCAs(ctx, owner)
	require.NoError(t, err)
	require.Len(t, cas, 4)
	target, host, err := svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)
	user, err := svc.UserCAPublicKeys(ctx, f.OrgID)
	require.NoError(t, err)
	as, err := oauth.ReadState(ctx, svc.pool)
	require.NoError(t, err)
	assert.Equal(t, []CA{
		{Purpose: CAPurposeUser, Generation: 1, PublicKey: user[0], RotationState: "standby"},
		{Purpose: CAPurposeTarget, Generation: 1, PublicKey: target[0], RotationState: "standby"},
		{Purpose: CAPurposeHost, Generation: 1, PublicKey: host[0], RotationState: "standby"},
		{Purpose: CAPurposeOAuth, Generation: as.Generation, PublicKey: string(as.PublicJWK), RotationState: "standby"},
	}, cas, "ListCAs creates the three CAs of the organization: user, target, host, then the AS key")

	now := time.Now()
	f.SSHHost(t, pool, 1, now.Add(-time.Hour), now.Add(24*time.Hour)) // pending
	revoked := f.SSHHost(t, pool, 2, now.Add(-time.Hour), now.Add(24*time.Hour))
	_, err = pool.Exec(ctx, "UPDATE ssh_host SET revoked_at = now() WHERE id = $1", revoked)
	require.NoError(t, err)
	f.SSHHost(t, pool, 3, now.Add(-48*time.Hour), now.Add(-time.Hour)) // expired
	_, err = svc.StartRotation(ctx, owner, CAPurposeHost, "")
	require.NoError(t, err)
	_, err = svc.StartRotation(ctx, owner, CAPurposeUser, "")
	require.NoError(t, err)
	renewed := f.SSHHost(t, pool, 4, now.Add(-time.Hour), now.Add(24*time.Hour))
	_, err = pool.Exec(ctx, "UPDATE ssh_host SET last_renewed_at = now() + interval '1 second' WHERE id = $1", renewed) // after the start, by DB time
	require.NoError(t, err)
	dbtest.Seed(t, pool).SSHHost(t, pool, 5, now.Add(-time.Hour), now.Add(24*time.Hour))

	cas, err = svc.ListCAs(ctx, f.Principal(f.AdminID))
	require.NoError(t, err)
	require.Len(t, cas, 3, "only instance admins see the AS key")
	assert.Equal(t, "rotating", cas[0].RotationState)
	assert.Equal(t, 0, cas[0].HostsPending, "hosts hold no user CA key")
	assert.Equal(t, 0, cas[1].HostsPending, "a CA in standby has nothing pending")
	assert.Equal(t, 1, cas[2].HostsPending)
	assert.Equal(t, "rotating", cas[2].RotationState)

	_, err = svc.ListCAs(ctx, f.Principal(f.MemberID))
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
}
