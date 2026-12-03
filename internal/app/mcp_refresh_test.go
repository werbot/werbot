package app

import (
	"bytes"
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/tunnel"
)

// session inserts an open session of user on resource served by the
// fixture's instance; run is its agent run (nil: a person).
func (s mcpStage) session(t *testing.T, user, resource uuid.UUID, run *uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, s.pool.QueryRow(context.Background(), `INSERT INTO session
		(org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, agent_run_id)
		VALUES ($1, $2, $3, $4, $5, '10.0.0.1', $6) RETURNING id`,
		s.f.OrgID, user, resource, s.f.GatewayID, s.f.InstanceID, run).Scan(&id))
	return id
}

// gw is the fixture's instance as the tunnel authenticates it.
func (s mcpStage) gw() tunnel.Gateway {
	return tunnel.Gateway{ID: s.f.GatewayID, InstanceID: s.f.InstanceID, OrgID: s.f.OrgID}
}

// age makes every upstream token last written a minute ago, so a forced refresh runs.
func (s mcpStage) age(t *testing.T) {
	t.Helper()
	s.exec(t, "UPDATE mcp_upstream_token SET updated_at = now() - interval '1 minute'")
}

func (s mcpStage) refresh(gw tunnel.Gateway, session uuid.UUID) (tunnel.Secret, time.Time, error) {
	return s.d.Refresh.RefreshCredential(context.Background(), gw, session)
}

// A refresh of an oauth session forces a new access token of the member
// (an agent's sponsor) with its expiry; one of an assertion session signs a
// new assertion.
func TestRefreshCredential(t *testing.T) {
	s := newMCPStage(t)
	jira := s.mcpRes(t, "oauth")
	s.connectUser(t, s.f.MemberID, jira)
	old := s.token(t, s.f.MemberID, jira)
	s.age(t)
	sec, exp, err := s.refresh(s.gw(), s.session(t, s.f.MemberID, jira, nil))
	require.NoError(t, err)
	assert.Equal(t, "bearer", sec.Kind)
	if bytes.Equal(sec.Value, old) || !bytes.Equal(sec.Value, s.token(t, s.f.MemberID, jira)) {
		t.Fatal("the refresh did not return the member's new access token")
	}
	assert.WithinDuration(t, time.Now().Add(time.Hour), exp, time.Minute)

	_, run := s.run(t, s.f.MemberID, "a1", 10)
	s.age(t)
	sec, _, err = s.refresh(s.gw(), s.session(t, s.f.MemberID, jira, &run))
	require.NoError(t, err)
	if !bytes.Equal(sec.Value, s.token(t, s.f.MemberID, jira)) {
		t.Fatal("an agent's refresh did not return its sponsor's token")
	}

	sid := s.session(t, s.f.MemberID, s.mcpRes(t, "assertion"), &run)
	first, exp, err := s.refresh(s.gw(), sid)
	require.NoError(t, err)
	assert.Equal(t, "assertion", first.Kind)
	assert.WithinDuration(t, time.Now().Add(900*time.Second), exp, 5*time.Second)
	second, _, err := s.refresh(s.gw(), sid)
	require.NoError(t, err)
	a, b := s.claims(t, first.Value), s.claims(t, second.Value)
	assert.NotEqual(t, a["jti"], b["jti"], "each refresh signs a new assertion")
	assert.Equal(t, run.String(), b["run"])
}

// A refresh needs an open session of the caller's instance on an mcp
// resource of its pool with auth_mode oauth or assertion; a refused grant
// disconnects the member.
func TestRefreshCredentialRefusals(t *testing.T) {
	s := newMCPStage(t)
	jira := s.mcpRes(t, "oauth")
	s.connectUser(t, s.f.MemberID, jira)
	sid := s.session(t, s.f.MemberID, jira, nil)

	other := s.gw()
	other.InstanceID = s.f.OtherInstanceID
	_, _, err := s.refresh(other, sid)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "another instance")
	_, _, err = s.refresh(s.gw(), uuid.New())
	require.ErrorIs(t, err, apperr.ErrNotFound, "unknown session")

	for _, res := range []uuid.UUID{s.f.ResourceID, s.mcpRes(t, "headers"), s.mcpRes(t, "none")} {
		_, _, err = s.refresh(s.gw(), s.session(t, s.f.MemberID, res, nil))
		wantConnect(t, err, connect.CodeFailedPrecondition, "credential cannot be refreshed")
	}

	s.exec(t, "UPDATE resource SET gateway_id = $2 WHERE id = $1", jira, s.f.OtherGatewayID)
	_, _, err = s.refresh(s.gw(), sid)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a resource of another pool")
	s.exec(t, "UPDATE resource SET gateway_id = $2 WHERE id = $1", jira, s.f.GatewayID)

	s.as.Set(func(c *mcptest.AuthConfig) { c.InvalidGrant = true })
	s.age(t)
	_, _, err = s.refresh(s.gw(), sid)
	wantConnect(t, err, connect.CodeFailedPrecondition, "mcp upstream not connected")

	s.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", sid)
	_, _, err = s.refresh(s.gw(), sid)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "an ended session")
}
