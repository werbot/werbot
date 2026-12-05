package identity

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/principal"
)

func TestCheckFreshMFA(t *testing.T) {
	const never = -1
	agent := uuid.New()
	agentCtx := stateCtx(principal.RoleOwner, "off", true, time.Minute)
	p, _ := principal.From(agentCtx)
	p.AgentID, p.RunID = &agent, &agent
	agentCtx = principal.With(agentCtx, p)

	for _, c := range []struct {
		name, want string
		ctx        context.Context
	}{
		{"no factor, off", "", stateCtx(principal.RoleOwner, "off", false, never)},
		{"factor, 4 minutes ago", "", stateCtx(principal.RoleMember, "off", true, 4*time.Minute)},
		{"factor, 6 minutes ago", "mfa required", stateCtx(principal.RoleOwner, "off", true, 6*time.Minute)},
		{"factor, never verified", "mfa required", stateCtx(principal.RoleOwner, "off", true, never)},
		{"no factor, admins: admin", "mfa required", stateCtx(principal.RoleAdmin, "admins", false, never)},
		{"no factor, admins: member", "", stateCtx(principal.RoleMember, "admins", false, never)},
		{"factor, fresh: agent token", "mfa required", agentCtx},
	} {
		err := CheckFreshMFA(c.ctx)
		if c.want == "" {
			assert.NoError(t, err, c.name)
			continue
		}
		assertRefused(t, err, c.want, c.name)
	}
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(CheckFreshMFA(context.Background())), "no principal")
}
