package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// lostGateway makes the first instance of the pool silent for as long as it takes to lose
// its sessions; the clients go on at the other instance that it returns.
func (s agentStage) lostGateway(t *testing.T) (other uuid.UUID) {
	t.Helper()
	other = dbtest.Instance(t, s.pool, s.f.OrgID, s.f.GatewayID)
	s.f.OnlineInstance(t, s.pool, other, "ssh")
	s.exec(t, "UPDATE gateway_instance SET last_seen_at = now() - interval '3 minutes' WHERE id = $1", s.f.InstanceID)
	_, err := s.stage4.d.Sessions.EndLost(t.Context(), session.EndLostAfter)
	require.NoError(t, err)
	return other
}

// end ends session id as its gateway does.
func (s agentStage) end(t *testing.T, instance, id uuid.UUID) {
	t.Helper()
	require.NoError(t, s.d.Sessions.End(t.Context(), s.f.OrgID, instance, id, "closed", nil, nil))
}

// TestAgentLimitAfterReturn: the sessions of a gateway that is away take no slot of
// max_concurrent. Once it is back they do: while the run has more than it may, it starts
// none, until so many have ended that one is free.
func TestAgentLimitAfterReturn(t *testing.T) {
	s := newAgentStage(t)
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "a1"), 100, 2)
	start := func(instance uuid.UUID) (uuid.UUID, error) {
		st := startOf(s.f, s.f.MemberID, time.Time{})
		st.AgentRunID, st.InstanceID = &run, instance
		return s.d.Sessions.Start(t.Context(), st)
	}
	two := func(instance uuid.UUID) (ids []uuid.UUID) {
		t.Helper()
		for range 2 {
			id, err := start(instance)
			require.NoError(t, err)
			ids = append(ids, id)
		}
		_, err := start(instance)
		require.ErrorContains(t, err, "agent limit exceeded")
		return ids
	}
	lost := two(s.f.InstanceID)
	other := s.lostGateway(t)
	fresh := two(other)

	_, err := s.d.Sessions.Settle(t.Context(), s.f.OrgID, s.f.InstanceID, lost)
	require.NoError(t, err)
	for _, end := range []func(){func() {}, func() { s.end(t, other, fresh[0]) }, func() { s.end(t, s.f.InstanceID, lost[0]) }} {
		end()
		_, err = start(other)
		require.ErrorContains(t, err, "agent limit exceeded")
	}
	s.end(t, s.f.InstanceID, lost[1])
	_, err = start(other)
	require.NoError(t, err)
}

// TestRelayLimitAfterReturn: the same for the relayed connections of a plan, which the
// relay checks before it opens one.
func TestRelayLimitAfterReturn(t *testing.T) {
	s, src := newAgentStage(t), newPlanSource()
	require.NoError(t, s.stage4.d.Plans.SetSource(src))
	src.set(s.f.OrgID, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitRelayConnections: 2}})
	s.stage4.d.Plans.Invalidate(s.f.OrgID)
	mux := http.NewServeMux()
	mux.Handle("GET /v1/ssh/{pool_id}", clientip.Middleware(nil)(s.stage4.d.Relay.SSHHandler()))
	admitted := func() bool {
		t.Helper()
		p := s.f.Principal(s.f.MemberID)
		p.AuthMethod = principal.AuthMethodOAuth
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, httptest.NewRequestWithContext(principal.With(t.Context(), p), http.MethodGet, "/v1/ssh/"+uuid.NewString(), nil))
		if res.Code == http.StatusNotFound { // the pool, asked for after the limit
			return true
		}
		require.Equal(t, http.StatusTooManyRequests, res.Code)
		require.Equal(t, "plan limit reached: relay_connections\n", res.Body.String())
		return false
	}
	two := func(instance uuid.UUID) (ids []uuid.UUID) {
		t.Helper()
		for range 2 {
			require.True(t, admitted())
			st := startOf(s.f, s.f.MemberID, time.Time{})
			st.InstanceID, st.Transport = instance, "relay"
			id, err := s.d.Sessions.Start(t.Context(), st)
			require.NoError(t, err)
			ids = append(ids, id)
		}
		require.False(t, admitted())
		return ids
	}
	lost := two(s.f.InstanceID)
	other := s.lostGateway(t)
	fresh := two(other)

	_, err := s.d.Sessions.Settle(t.Context(), s.f.OrgID, s.f.InstanceID, lost)
	require.NoError(t, err)
	assert.False(t, admitted(), "four of two")
	s.end(t, other, fresh[0])
	assert.False(t, admitted(), "three of two")
	s.end(t, s.f.InstanceID, lost[0])
	assert.False(t, admitted(), "two of two")
	s.end(t, s.f.InstanceID, lost[1])
	assert.True(t, admitted(), "one of two")
}
