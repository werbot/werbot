package app

import (
	"bytes"
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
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

// An agent's session of a site gets the primary credential, as a person's: its
// requests are checked one by one, so there is no agent_readonly credential.
// A database keeps its own (TestStartSessionAgentSlot).
func TestStartSessionAgentPrimary(t *testing.T) {
	s := newAppsStage(t)
	ctx := context.Background()
	require.NoError(t, s.stage4.d.Credential.Set(ctx, s.f.OrgID, s.site, credential.SlotPrimary, connector.CredentialAPIKey, primaryPW))
	for _, agent := range []bool{false, true} {
		sec, err := s.d.Credentials.Reveal(ctx, tunnel.SessionStart{OrgID: s.f.OrgID, ResourceID: s.site, AgentRunID: runIf(agent)}, "site")
		require.NoError(t, err, "agent %v", agent)
		if !bytes.Equal(sec.Value, primaryPW) {
			t.Fatalf("agent %v did not get the primary credential", agent)
		}
	}

	pg := s.pg(t)
	_, err := s.d.Credentials.Reveal(ctx, tunnel.SessionStart{OrgID: s.f.OrgID, ResourceID: pg, AgentRunID: runIf(true)}, "postgres")
	wantConnect(t, err, connect.CodeFailedPrecondition, "agent credential not verified")
}

// runIf is a new agent run id for an agent's session, nil for a person's.
func runIf(agent bool) *uuid.UUID {
	if !agent {
		return nil
	}
	id := uuid.New()
	return &id
}
