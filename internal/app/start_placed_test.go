package app

import (
	"context"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// startOf is an exec session of user at the first instance of f, signed in at at.
func startOf(f dbtest.Fixture, user uuid.UUID, at time.Time) tunnel.SessionStart {
	return tunnel.SessionStart{OrgID: f.OrgID, GatewayID: f.GatewayID, InstanceID: f.InstanceID, UserID: user, ResourceID: f.ResourceID,
		ClientIP: netip.MustParseAddr("10.0.0.1"), Kind: "exec", Command: "ls", AuthAt: at}
}

// waits runs st, which has to wait for a place, runs change meanwhile and returns the answer.
func waits(t *testing.T, sessions tunnel.Sessions, st tunnel.SessionStart, change func()) error {
	t.Helper()
	places := sessions.(tunnelSessions).starts
	free := places.fill(t, st.OrgID, st.UserID)
	got := make(chan error, 1)
	go func() { _, err := sessions.Start(t.Context(), st); got <- err }()
	require.Eventually(t, func() bool { return places.queued(st.OrgID, st.UserID) == startsAtOnce+1 }, 10*time.Second, time.Millisecond)
	change()
	require.Empty(t, got, "the start waits")
	free()
	err := <-got
	assert.Zero(t, places.people())
	return err
}

// What changed while a start waited for its place counts: the membership, the sign-out and
// the run of an agent are read after the wait. Nothing is recorded for a refused start.
func TestStartAfterWait(t *testing.T) {
	s := newAgentStage(t)
	s.f.OnlineInstance(t, s.pool, s.f.InstanceID, "ssh", session.RecheckCapability)
	b := dbtest.Seed(t, s.pool)
	before := dbtest.Rows(t, s.pool, b.OrgID)
	owner := principal.With(t.Context(), s.f.Principal(s.f.OwnerID))
	for name, tc := range map[string]struct {
		agent  bool
		change func(t *testing.T, user, run uuid.UUID)
		want   error
	}{
		"removed": {change: func(t *testing.T, user, _ uuid.UUID) {
			require.NoError(t, s.stage4.d.Identity.RemoveMember(owner, user))
		}, want: apperr.ErrNotFound},
		"disabled": {change: func(t *testing.T, user, _ uuid.UUID) {
			s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", s.f.OrgID, user)
		}, want: apperr.ErrNotFound},
		"signed out": {change: func(t *testing.T, user, _ uuid.UUID) {
			require.NoError(t, dbx.InOrg(t.Context(), s.pool, s.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
				return s.stage4.d.Identity.RevokeSessions(t.Context(), tx, s.f.OrgID, user, identity.ReasonIdP)
			}))
		}, want: session.ErrSessionsRevoked},
		"sponsor removed": {agent: true, change: func(t *testing.T, user, _ uuid.UUID) {
			require.NoError(t, s.stage4.d.Identity.RemoveMember(owner, user))
		}},
		"run paused": {agent: true, change: func(t *testing.T, _, run uuid.UUID) {
			s.exec(t, "UPDATE agent_run SET status = 'paused' WHERE id = $1", run)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			user := dbtest.User(t, s.pool, s.f.OrgID, "member")
			at, err := s.d.Sessions.Now(t.Context())
			require.NoError(t, err)
			st := startOf(s.f, user, at)
			var run uuid.UUID
			if tc.agent {
				_, run = s.run(t, user, "a-"+user.String()[:8], 10)
				st.AgentRunID = &run
			}
			sessions := func() (n int) {
				require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event WHERE org_id = $1 AND actor_user_id = $2 AND action = 'session.start'", s.f.OrgID, user).Scan(&n))
				return n
			}
			require.NoError(t, waits(t, s.d.Sessions, st, func() {}), "nothing changed")
			require.Equal(t, 1, sessions())
			err = waits(t, s.d.Sessions, st, func() { tc.change(t, user, run) })
			if tc.agent {
				assertFailedPrecondition(t, err, "agent run is not active")
			} else {
				require.ErrorIs(t, err, tc.want)
			}
			assert.Equal(t, 1, sessions())
		})
	}
	assert.Equal(t, before, dbtest.Rows(t, s.pool, b.OrgID))
}

// The policy decides a start of support as it is after the wait for the place.
func TestSupportStartAfterWait(t *testing.T) {
	s := newSupportPolicy(t)
	s.bindStaff(t)
	s.f.OnlineInstance(t, s.pool, s.f.InstanceID, "ssh", session.RecheckCapability)
	server := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Sessions
	require.NoError(t, waits(t, server, s.starts(s.staff, "exec"), func() {}))
	err := waits(t, server, s.starts(s.staff, "exec"), func() {
		s.exec(t, "DELETE FROM access_binding WHERE org_id = $1 AND subject_id = $2", s.f.OrgID, s.staff)
	})
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
}

// The start of an agent takes a place of its sponsor, and none while it waits for a slot of
// max_concurrent.
func TestAgentStartPlace(t *testing.T) {
	s := newAgentStage(t)
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "a1"), 100, 1)
	start := s.waiting(t, time.Minute)
	st := startOf(s.f, s.f.MemberID, time.Time{})
	st.AgentRunID = &run
	require.NoError(t, waits(t, s.d.Sessions, st, func() {
		_, err := s.startExec(s.f.OtherMemberID, nil)
		assert.NoError(t, err, "another person")
	}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiting := s.d.Sessions.(tunnelSessions).waiting
	got := make(chan error, startsAtOnce)
	for range startsAtOnce {
		go func() { _, err := start(ctx, run); got <- err }()
	}
	require.Eventually(t, func() bool { return len(waiting) == startsAtOnce }, 10*time.Second, time.Millisecond)
	for range 10 {
		time.Sleep(openRetry)
		short, stop := context.WithTimeout(t.Context(), 10*time.Second)
		_, err := s.d.Sessions.Start(short, startOf(s.f, s.f.MemberID, time.Time{}))
		stop()
		require.NoError(t, err, "a start of the sponsor beside the agents that wait")
	}
	assert.Empty(t, got)
	cancel()
	for range startsAtOnce {
		require.Error(t, <-got)
	}
}

// A start waits longer than blindWait only when its gateway decides the session again.
func TestStartBlindWait(t *testing.T) {
	s := newAgentStage(t)
	st := startOf(s.f, s.f.MemberID, time.Time{})
	for name, tc := range map[string]struct {
		capability string
		want       error
	}{"decides again": {session.RecheckCapability, nil}, "does not": {session.HostCertCapability, errTooManyStarts}} {
		t.Run(name, func(t *testing.T) {
			s.f.OnlineInstance(t, s.pool, s.f.InstanceID, "ssh", tc.capability)
			require.NoError(t, waits(t, s.d.Sessions, st, func() {}), "a short wait")
			places := s.d.Sessions.(tunnelSessions).starts
			free := places.fill(t, st.OrgID, st.UserID)
			defer free()
			ctx, cancel := context.WithTimeout(t.Context(), blindWait+3*time.Second)
			defer cancel()
			begin := time.Now()
			_, err := s.d.Sessions.Start(ctx, st)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				assert.Less(t, time.Since(begin), blindWait+2*time.Second)
			} else {
				require.ErrorIs(t, err, context.DeadlineExceeded, "it waits as long as its call")
			}
			assert.GreaterOrEqual(t, time.Since(begin), blindWait)
		})
	}
}

// 50 starts of one person at once all succeed, also while a gateway of another organization,
// where the person is no member, keeps naming that person.
func TestStartsOfForeignGateway(t *testing.T) {
	const honest, flood = 50, 400
	s := newAgentStage(t)
	s.f.OnlineInstance(t, s.pool, s.f.InstanceID, "ssh", session.RecheckCapability)
	b := dbtest.Seed(t, s.pool)
	before := dbtest.Rows(t, s.pool, b.OrgID)
	all := func() (slowest time.Duration) {
		t.Helper()
		took := make(chan time.Duration, honest)
		for range honest {
			go func() {
				begin := time.Now()
				_, err := s.startExec(s.f.MemberID, nil)
				assert.NoError(t, err)
				took <- time.Since(begin)
			}()
		}
		for range honest {
			slowest = max(slowest, <-took)
		}
		return slowest
	}
	alone := all()

	ctx, cancel := context.WithCancel(t.Context())
	foreign := startOf(b, s.f.MemberID, time.Now())
	var refused atomic.Int64
	var workers sync.WaitGroup
	for range flood {
		workers.Go(func() {
			for ctx.Err() == nil {
				if _, err := s.d.Sessions.Start(ctx, foreign); ctx.Err() == nil {
					assert.ErrorIs(t, err, apperr.ErrNotFound)
					refused.Add(1)
				}
			}
		})
	}
	places := s.d.Sessions.(tunnelSessions).starts
	require.Eventually(t, func() bool { return refused.Load() > flood }, 10*time.Second, time.Millisecond)
	beside := all()
	assert.Zero(t, places.queued(b.OrgID, s.f.MemberID), "they wait for no place")
	cancel()
	workers.Wait()
	t.Logf("slowest of %d starts: %v alone, %v beside the foreign gateway, %d of its starts refused", honest, alone, beside, refused.Load())
	assert.Zero(t, places.people())
	assert.Equal(t, before, dbtest.Rows(t, s.pool, b.OrgID))
}
