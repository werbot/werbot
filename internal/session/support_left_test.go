package session

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// endsIn moves the end of the access of support to d from now by the database clock.
func (e supportEnv) endsIn(t *testing.T, d time.Duration) {
	t.Helper()
	e.exec(t, `UPDATE membership SET created_at = created_at - interval '3 hours', expires_at = clock_timestamp() + make_interval(secs => $2)
		WHERE user_id = $1`, e.support, d.Seconds())
}

// TestStartTellsAccessLeft: a start tells what is left of a support access by the clock
// of the database, also to the run of an agent, and nothing to a regular member.
func TestStartTellsAccessLeft(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	left := func(user uuid.UUID, run *uuid.UUID) (left time.Duration) {
		t.Helper()
		_, err := e.svc.Start(bg, Start{OrgID: e.org, UserID: user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
			ClientIP: netip.MustParseAddr("10.0.0.1"), AgentRunID: run, AccessLeft: &left})
		require.NoError(t, err)
		return left
	}
	about := func(want, got time.Duration) {
		t.Helper()
		assert.LessOrEqual(t, got, want)
		assert.Greater(t, got, want-time.Minute)
	}
	about(time.Hour, left(e.support, nil))
	agent := dbtest.Agent(t, e.pool, e.org, e.support, "a1")
	run := dbtest.AgentRun(t, e.pool, e.org, agent, 10, 4)
	about(time.Hour, left(e.support, &run))
	e.endsIn(t, 10*time.Minute)
	about(10*time.Minute, left(e.support, nil))
	assert.Zero(t, left(e.user, nil))
}

// TestStartAsTheAccessEnds: an access that ends between the check of the membership and
// the insert still has a time, which ends the session at once.
func TestStartAsTheAccessEnds(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	var left time.Duration
	require.NoError(t, dbx.InOrg(bg, e.pool, e.org, e.support, func(tx pgx.Tx) error {
		// the check reads now(), the start of this transaction, which is before the end
		e.endsIn(t, 50*time.Millisecond)
		if _, err := tx.Exec(bg, "SELECT pg_sleep(0.1)"); err != nil {
			return err
		}
		_, err := insertSession(bg, tx, Start{OrgID: e.org, UserID: e.support, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
			ClientIP: netip.MustParseAddr("10.0.0.1"), Kind: "terminal", Front: "ssh", Transport: "tcp", AccessLeft: &left})
		return err
	}))
	assert.Equal(t, time.Millisecond, left)
}

// TestSupportLeft: the access lasts until its end, also before the job removes the
// membership, and not longer than the membership; it is that of the request and the
// organization of the principal.
func TestSupportLeft(t *testing.T) {
	e := setupSupport(t)
	p := principal.Principal{UserID: e.support, OrgID: e.org, SupportRequestID: &e.request}
	left := func(p principal.Principal) time.Duration {
		t.Helper()
		d, err := e.svc.SupportLeft(bg, p)
		require.NoError(t, err)
		return d
	}
	assert.Zero(t, left(p), "nobody approved it")
	dbtest.GrantSupport(t, e.pool, e.request)
	assert.InDelta(t, time.Hour, left(p), float64(time.Minute))

	other, unknown := p, uuid.New()
	other.OrgID = dbtest.Org(t, e.pool)
	assert.Zero(t, left(other), "in another organization")
	other = p
	other.SupportRequestID = &unknown
	assert.Zero(t, left(other), "by another request")
	other.SupportRequestID = nil
	assert.Zero(t, left(other), "no support")

	e.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", e.support)
	assert.Zero(t, left(p), "disabled")
	e.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE user_id = $1", e.support)
	assert.NotZero(t, left(p))
	ctx, cancel := context.WithCancel(bg)
	cancel()
	d, err := e.svc.SupportLeft(ctx, p)
	require.Error(t, err, "not read")
	assert.Zero(t, d)

	e.endsIn(t, -time.Second)
	assert.Zero(t, left(p), "expired, the membership is there")
	dbtest.EndSupport(t, e.pool, e.request)
	assert.Zero(t, left(p), "revoked")
}

// TestSessionSupport: the request of a session is told to the instance that serves it,
// for its resource; nil for one of a member. The answer is the same after the
// access and after the session.
func TestSessionSupport(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	ofSupport, ofMember := e.started(t, e.support), e.started(t, e.user)
	org := dbtest.Org(t, e.pool)
	res := dbtest.Resource(t, e.pool, e.org, "other", nil)
	check := func() {
		t.Helper()
		got, err := e.svc.SessionSupport(bg, e.org, e.a, e.res, ofSupport)
		require.NoError(t, err)
		assert.Equal(t, &e.request, got)
		got, err = e.svc.SessionSupport(bg, e.org, e.a, e.res, ofMember)
		require.NoError(t, err)
		assert.Nil(t, got)
		for name, k := range map[string][4]uuid.UUID{
			"another instance":     {e.org, e.b, e.res, ofSupport},
			"another organization": {org, e.a, e.res, ofSupport},
			"another resource":     {e.org, e.a, res, ofSupport},
			"no session":           {e.org, e.a, e.res, uuid.New()},
		} {
			_, err := e.svc.SessionSupport(bg, k[0], k[1], k[2], k[3])
			assert.ErrorIs(t, err, apperr.ErrNotFound, name)
		}
	}
	check()
	dbtest.EndSupport(t, e.pool, e.request)
	check()
	e.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE org_id = $1", e.org)
	check()
}
