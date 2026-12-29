package app

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/ratelimit"
	"github.com/werbot/werbot/internal/tenancy"
)

// endAccess are the procedures that end an access, sign out or lead to another organization,
// the second factor that most of them ask for, and the lists in which a person finds what
// to end or where to go. orglife.MayEndAccess is too wide for this: it counts almost every change.
var endAccess = map[string]bool{
	werbotv1connect.AuthServiceLogoutProcedure:                 true,
	werbotv1connect.AuthServiceGetSessionProcedure:             true, // without it nobody gets to a page
	werbotv1connect.SystemServiceGetFeaturesProcedure:          true, // without it the menu has no functions
	werbotv1connect.AuthServiceListMyOrganizationsProcedure:    true,
	werbotv1connect.AuthServiceSwitchOrganizationProcedure:     true,
	werbotv1connect.AuthServiceBeginStepUpProcedure:            true,
	werbotv1connect.AuthServiceCompleteStepUpProcedure:         true,
	werbotv1connect.SessionServiceListSessionsProcedure:        true,
	werbotv1connect.SessionServiceTerminateSessionProcedure:    true,
	werbotv1connect.LockServiceCreateLockProcedure:             true,
	werbotv1connect.AgentServiceListRunsProcedure:              true,
	werbotv1connect.AgentServiceEndRunProcedure:                true,
	werbotv1connect.CLISessionServiceRevokeCLISessionProcedure: true,
	werbotv1connect.AccessRequestServiceDenyProcedure:          true,
	werbotv1connect.AccessRequestServiceRevokeGrantProcedure:   true,
	werbotv1connect.SupportAccessServiceRevokeAccessProcedure:  true,
	werbotv1connect.MemberServiceRemoveMemberProcedure:         true,
}

// operatorServices are the services of who runs the installation, whatever happens in the
// organization they are signed in to. The last two are of werbot-ee: the console, and the
// list of the plans, without which its pages do not open.
var operatorServices = []string{"/" + werbotv1connect.InstanceServiceName + "/", "/" + werbotv1connect.LicenseServiceName + "/",
	"/werbot.ee.v1.CloudOperatorService/", "/werbot.ee.v1.CloudService/ListPlans"}

// endsAccess reports whether path has the second bucket of ratelimit.Middleware.
func endsAccess(path string) bool {
	return endAccess[path] || slices.ContainsFunc(operatorServices, func(service string) bool { return strings.HasPrefix(path, service) })
}

// limitRequests is next behind the limits that the plan of an organization sets for a request.
// An unknown plan sets none.
func (s *services) limitRequests(next http.Handler, reg *metrics.Registry) http.Handler {
	return ratelimit.Middleware(next, func(ctx context.Context, org uuid.UUID) ratelimit.Plan {
		plan, _ := s.Plans.Get(ctx, org)
		perMinute, statement := limits.OfRequest(plan)
		return ratelimit.Plan{Rate: perMinute, StatementTimeout: statement}
	}, endsAccess, reg)
}

// contextOrg is the organization that ctx works for: that of the caller of a request, or of a job.
func contextOrg(ctx context.Context) uuid.UUID {
	if p, ok := principal.From(ctx); ok {
		return p.OrgID
	}
	org, _ := tenancy.OrgFrom(ctx)
	return org
}
