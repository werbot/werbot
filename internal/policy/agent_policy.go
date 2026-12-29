package policy

import (
	"context"
	"net/netip"
	"time"

	"github.com/google/uuid"
)

// AgentPolicy decides for one agent on one state of the policy: read and
// compiled once, however many commands it tests.
type AgentPolicy struct{ v view }

// AgentPolicy is the policy of orgID as it is now for agentID (none in the
// snapshot: ErrNotFound) from ip at the time at (zero: now), outside any run.
func (s *Service) AgentPolicy(ctx context.Context, orgID, agentID uuid.UUID, ip netip.Addr, at time.Time) (AgentPolicy, error) {
	v, err := s.read(ctx, orgID, subject{agent: &agentID}, ip, at)
	if err != nil {
		return AgentPolicy{}, err
	}
	v.ps = s.compile(ctx, v.snap)
	return AgentPolicy{v}, nil
}

// Reaches reports whether AgentResources would list resourceID.
func (a AgentPolicy) Reaches(resourceID uuid.UUID) bool {
	c, err := a.v.locate(resourceID)
	return err == nil && c.ps.Authorize(c.operation()).Allow
}

// TestCommand is TestCommandAgent of command from "~" on this state.
func (a AgentPolicy) TestCommand(ctx context.Context, resourceID uuid.UUID, command string) (CommandResult, error) {
	c, err := a.v.locate(resourceID)
	if err != nil {
		return CommandResult{}, err
	}
	return c.testCommand(ctx, command, "")
}
