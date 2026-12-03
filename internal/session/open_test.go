package session

import (
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// OpenSession finds an open person or agent session of the instance with
// its user, resource and run; another instance's is PermissionDenied, an
// ended one FailedPrecondition, an unknown or another organization's NotFound.
func TestOpenSession(t *testing.T) {
	e := setup(t)
	person := e.open(t, &e.a, 0)
	got, err := e.svc.OpenSession(bg, e.org, e.a, person)
	require.NoError(t, err)
	assert.Equal(t, OpenSession{UserID: e.user, ResourceID: e.res, ClientIP: netip.MustParseAddr("10.0.0.1")}, got)

	run := e.agentRun(t, "a1")
	agent, err := e.startAgent(&run, nil, nil)
	require.NoError(t, err)
	got, err = e.svc.OpenSession(bg, e.org, e.a, agent)
	require.NoError(t, err)
	assert.Equal(t, OpenSession{UserID: e.user, ResourceID: e.res, ClientIP: netip.MustParseAddr("10.0.0.1"), AgentRunID: &run}, got)

	_, err = e.svc.OpenSession(bg, e.org, e.b, person)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "another instance")
	_, err = e.svc.OpenSession(bg, e.org, uuid.New(), person)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an unknown instance")

	require.NoError(t, e.svc.End(bg, e.org, e.a, person, "closed", nil, nil))
	_, err = e.svc.OpenSession(bg, e.org, e.a, person)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "ended")

	_, err = e.svc.OpenSession(bg, e.org, e.a, uuid.New())
	require.ErrorIs(t, err, apperr.ErrNotFound, "unknown session")
	other := dbtest.Org(t, e.pool)
	_, err = e.svc.OpenSession(bg, other, e.a, agent)
	require.ErrorIs(t, err, apperr.ErrNotFound, "another organization")
}
