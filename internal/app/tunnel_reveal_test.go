package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/tunnel"
)

// A type that accepts no credential can have none stored: Reveal answers the
// empty secret without the credential service (nil here).
func TestRevealSkipsTypesWithoutCredentials(t *testing.T) {
	for _, typ := range []string{"tcp", "udp"} {
		sec, err := tunnelCredentials{}.Reveal(context.Background(), tunnel.SessionStart{OrgID: uuid.New(), ResourceID: uuid.New()}, typ)
		require.NoError(t, err, typ)
		assert.Empty(t, sec, typ)
	}
}

// runIf is a new agent run id for an agent's session, nil for a person's.
func runIf(agent bool) *uuid.UUID {
	if !agent {
		return nil
	}
	id := uuid.New()
	return &id
}
