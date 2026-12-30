package orglife

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestGateLeavesEmergencySetting: in a suspended organization and with a frozen plan the
// gate lets only an owner in a browser through to the settings, for the interceptor to
// read what the request names, and without the principal. Nobody else, no other state and no other procedure.
func TestGateLeavesEmergencySetting(t *testing.T) {
	r := newGateRig()
	id := uuid.New()
	owner := principal.Principal{UserID: uuid.New(), OrgID: r.a, Role: principal.RoleOwner, OrgState: orgstate.Active, AuthMethod: principal.AuthMethodCookie}
	with := func(change func(p *principal.Principal)) *principal.Principal {
		p := owner
		change(&p)
		return &p
	}
	const update = werbotv1connect.SettingsServiceUpdateSettingsProcedure
	for _, state := range []string{orgstate.Active, orgstate.Suspended} { // the plan of a is frozen
		want := map[string]string{orgstate.Active: refusedFrozen, orgstate.Suspended: refusedSuspended}[state]
		in := func(change func(p *principal.Principal)) *principal.Principal {
			return with(func(p *principal.Principal) { p.OrgState = state; change(p) })
		}
		_, refusal := r.ask(t, update, in(func(*principal.Principal) {}))
		assert.Empty(t, refusal, state)
		assert.False(t, r.known, "%s: without GuardSettings nobody has asked", state)
		_, refusal = r.ask(t, changeCore, in(func(*principal.Principal) {}))
		assert.Equal(t, want, refusal, "another procedure")
		for name, p := range map[string]*principal.Principal{
			"admin":       in(func(p *principal.Principal) { p.Role = principal.RoleAdmin }),
			"member":      in(func(p *principal.Principal) { p.Role = principal.RoleMember }),
			"API":         in(func(p *principal.Principal) { p.AuthMethod = principal.AuthMethodOAuth }),
			"agent":       in(func(p *principal.Principal) { p.AgentID, p.RunID = &id, &id }),
			"support":     in(func(p *principal.Principal) { p.SupportRequestID = &id }),
			"unknown way": in(func(p *principal.Principal) { p.AuthMethod = "" }),
		} {
			_, refusal = r.ask(t, update, p)
			assert.Equal(t, want, refusal, "%s: %s", state, name)
		}
	}
	for state, want := range map[string]string{orgstate.PendingDeletion: refusedPending, principal.OrgPurging: refusedPurging, "archived": "unavailable"} {
		_, refusal := r.ask(t, update, with(func(p *principal.Principal) { p.OrgState = state }))
		assert.Equal(t, want, refusal)
	}
}

// TestOnlyEntrySettings: what the interceptor takes for a change of these settings alone.
func TestOnlyEntrySettings(t *testing.T) {
	for name, c := range map[string]struct {
		paths []string
		want  bool
	}{
		"emergency":     {[]string{"support_emergency_access"}, true},
		"MSP":           {[]string{"msp_access"}, true},
		"both":          {[]string{"msp_access", "support_emergency_access"}, true},
		"nothing":       {nil, false},
		"another":       {[]string{"require_mfa"}, false},
		"another last":  {[]string{"support_emergency_access", "require_mfa"}, false},
		"another first": {[]string{"require_mfa", "support_emergency_access"}, false},
		"beside both":   {[]string{"support_emergency_access", "msp_access", "require_mfa"}, false},
	} {
		msg := &werbotv1.UpdateSettingsRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: c.paths}}
		assert.Equal(t, c.want, onlyEntrySettings(connect.NewRequest(msg)), name)
	}
	assert.False(t, onlyEntrySettings(connect.NewRequest(&werbotv1.CreateTeamRequest{})), "another request")
}
