package session

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The last heartbeat of the instance itself tells whether it decides a
// session again; a missing instance and one of another organization do not.
func TestRechecks(t *testing.T) {
	e := setup(t)
	rechecks := func(org, instance uuid.UUID) bool {
		ok, err := e.svc.Rechecks(bg, org, instance)
		require.NoError(t, err)
		return ok
	}
	e.exec(t, "UPDATE gateway_instance SET connectors = '{ssh}' WHERE id = $1", e.a)
	assert.False(t, rechecks(e.org, e.a), "an older gateway")
	e.exec(t, "UPDATE gateway_instance SET connectors = $1 WHERE id = $2", []string{"ssh", RecheckCapability}, e.a)
	assert.True(t, rechecks(e.org, e.a))
	assert.False(t, rechecks(e.org, e.b), "another instance of the pool")
	assert.False(t, rechecks(e.org, uuid.New()), "no instance")
	assert.False(t, rechecks(uuid.New(), e.a), "another organization")

	canceled, cancel := context.WithCancel(bg)
	cancel()
	ok, err := e.svc.Rechecks(canceled, e.org, e.a)
	require.Error(t, err)
	assert.False(t, ok, "a failed read")
}
