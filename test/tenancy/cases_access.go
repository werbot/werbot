package tenancy

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

func init() {
	autos("AccessService", "DeleteBinding", "ListBindings")
	Case("/werbot.v1.AccessService/CreateBinding", AutoWith(`{"subjectType": "user"}`))

	autos("AccessRequestService", "Deny", "ExplainCommand", "GetRequest", "ListGrants", "ListRequests", "ReviewBreakGlass", "RevokeGrant")
	Case("/werbot.v1.AccessRequestService/Approve", accGoverned(Auto))
	Case("/werbot.v1.AccessRequestService/CreateRequest", accGoverned(Auto))
	Case("/werbot.v1.AccessRequestService/Cancel", accAsMember)
}

// accGoverned runs fn once A's approval policy governs A's resource for
// every user (the fixture's selects nothing), so a request of A, and an
// approval of A's pending request, reach their work.
func accGoverned(fn CaseFunc) CaseFunc {
	return func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		t.Helper()
		c := werbotv1connect.NewApprovalPolicyServiceClient(e.Srv.ClientAs(t, e.A, e.A.Owner), e.Srv.URL)
		_, err := c.UpdateApprovalPolicy(t.Context(), connect.NewRequest(&werbotv1.UpdateApprovalPolicyRequest{
			Id: e.A.ApprovalPolicy.String(), Name: e.A.Name, Mode: "manual",
			ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{e.A.Resource.String()}},
			Requesters:       &werbotv1.Subjects{AllUsers: true},
		}))
		require.NoError(t, err)
		fn(t, e, m)
	}
}

// accAsMember is Auto called by A's member, the requester of A's request.
func accAsMember(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	require.NoError(t, autoErr(t, e, m, "", probe{caller: e.A, user: e.A.Member, attack: e.BIDs, control: e.AIDs}))
}
