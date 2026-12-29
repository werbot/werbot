package orglife

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestGateSupportExemptions: an owner decides about support in a suspended organization
// and with a frozen plan, not in one that is blocked or being deleted. A request and the end of
// the own access pass in every state, which is that of the person's own organization.
func TestGateSupportExemptions(t *testing.T) {
	const service, update = "/werbot.v1.SupportAccessService/", "/werbot.v1.ResourceService/UpdateResource"
	person := []string{service + "RequestAccess", service + "EndAccess"}
	owner := []string{service + "ApproveRequest", service + "DenyRequest", service + "RevokeAccess"}
	reads := []string{service + "ListRequests", service + "GetRequest"}
	for _, c := range []struct {
		name, state, role string
		frozen            bool
		refusal           string // of update
		owner, reads      string // refusals; "": served
	}{
		{"suspended", orgstate.Suspended, principal.RoleOwner, false, refusedSuspended, "", ""},
		{"suspended, frozen plan", orgstate.Suspended, principal.RoleOwner, true, refusedSuspended, "", ""},
		{"frozen plan", orgstate.Active, principal.RoleOwner, true, refusedFrozen, "", ""},
		{"blocked", orgstate.Blocked, principal.RoleOwner, false, refusedBlocked, refusedBlocked, refusedBlocked},
		{"pending deletion, owner", orgstate.PendingDeletion, principal.RoleOwner, false, refusedPending, refusedPending, ""},
		{"pending deletion, admin", orgstate.PendingDeletion, principal.RoleAdmin, false, refusedPending, refusedPending, refusedPending},
		{"purge", principal.OrgPurging, principal.RoleOwner, false, refusedPurging, refusedPurging, refusedPurging},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newGateRig()
			p := principal.Principal{UserID: uuid.New(), OrgID: r.b, Role: c.role, OrgState: c.state}
			if c.frozen {
				p.OrgID = r.a
			}
			refusals := func(want string, requests ...string) {
				t.Helper()
				for _, request := range requests {
					_, got := r.ask(t, request, &p)
					assert.Equal(t, want, got, request)
				}
			}
			refusals(c.refusal, update)
			refusals("", person...)
			refusals(c.owner, owner...)
			refusals(c.reads, reads...)
			refusals(c.refusal, service+"NewMethod")
		})
	}
}
