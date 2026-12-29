//go:build cluster

package cluster

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// aliceAccess is what alice has on a resource of its own, with an open session on gw1.
type aliceAccess struct {
	resource string // its name
	id       string // of the resource
	open     *Shell
	takeAway func(context.Context) error
}

// openAccesses gives alice accesses that are taken away in different ways: a binding,
// a grant, a binding of a resource that gets a lock, and one of a resource that gets a rule.
func openAccesses(t *testing.T) []aliceAccess {
	t.Helper()
	list := []aliceAccess{newAccess(t, "fo-binding"), newAccess(t, "fo-grant"), newAccess(t, "fo-lock"), newAccess(t, "fo-rule")}
	bindings := map[string]string{}
	for _, a := range list {
		if a.resource != "fo-grant" {
			bindings[a.resource] = st.createBinding(t, st.Edge, a.resource)
		}
	}
	grant := newGrant(t, list[1].id)
	list[0].takeAway = func(ctx context.Context) error {
		_, err := st.Edge.Access.DeleteBinding(ctx, connect.NewRequest(&werbotv1.DeleteBindingRequest{Id: bindings["fo-binding"]}))
		return err
	}
	list[1].takeAway = func(ctx context.Context) error {
		_, err := st.Edge.AccessRequests.RevokeGrant(ctx, connect.NewRequest(&werbotv1.RevokeGrantRequest{Id: grant, Reason: "failover"}))
		return err
	}
	list[2].takeAway = func(ctx context.Context) error {
		_, err := st.Edge.Locks.CreateLock(ctx, connect.NewRequest(&werbotv1.CreateLockRequest{TargetType: "resource", TargetId: list[2].id, Reason: "failover"}))
		return err
	}
	list[3].takeAway = func(ctx context.Context) error { // the addresses of the stand are in no country
		_, err := st.Edge.Policy.SetResourceRules(ctx, connect.NewRequest(&werbotv1.SetResourceRulesRequest{
			ResourceId: list[3].id, Countries: []*werbotv1.CountryRule{{Country: "NL", Effect: "allow"}}}))
		return err
	}
	for i, a := range list {
		require.Eventually(t, func() bool { return opensOnBoth(a.resource) == nil }, ReconnectMax, 100*time.Millisecond, a.resource)
		list[i].open = OpenShell(t, st.Dial(t, st.Addr(t, "nginx", 2201), "alice+"+a.resource))
		list[i].open.Mark(t, "open")
	}
	return list
}

// newAccess creates the resource name, target under another name; it goes with the test.
func newAccess(t *testing.T, name string) aliceAccess {
	t.Helper()
	ctx := context.Background()
	target, err := st.Edge.Resources.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: st.Resources["target"].String()}))
	require.NoError(t, err)
	res, err := st.Edge.Resources.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: name, Type: "ssh", GatewayId: st.PoolID.String(), Config: target.Msg.GetResource().GetConfig()}))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	t.Cleanup(func() {
		_, err := st.Edge.Resources.DeleteResource(ctx, connect.NewRequest(&werbotv1.DeleteResourceRequest{Id: id}))
		assert.NoError(t, err)
	})
	_, err = st.Edge.Resources.SetCredential(ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{ResourceId: id, Kind: "password", Value: []byte("werbot-target")}))
	require.NoError(t, err)
	st.Resources[name] = uuid.MustParse(id) // createBinding asks it by name
	return aliceAccess{resource: name, id: id}
}

// newGrant gives alice a grant of an hour for resource, by a policy that approves at once,
// and returns its id.
func newGrant(t *testing.T, resource string) string {
	t.Helper()
	ctx := context.Background()
	pol, err := st.Edge.ApprovalPolicies.CreateApprovalPolicy(ctx, connect.NewRequest(&werbotv1.CreateApprovalPolicyRequest{
		Name: "failover", Mode: "auto", Requesters: &werbotv1.Subjects{Users: []string{st.AliceID.String()}},
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{resource}}}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := st.Edge.ApprovalPolicies.DeleteApprovalPolicy(ctx, connect.NewRequest(&werbotv1.DeleteApprovalPolicyRequest{Id: pol.Msg.GetApprovalPolicy().GetId()}))
		assert.NoError(t, err)
	})
	req, err := st.Edge.AccessRequests.CreateRequest(ctx, connect.NewRequest(&werbotv1.CreateRequestRequest{ResourceId: resource, Duration: durationpb.New(time.Hour)}))
	require.NoError(t, err)
	require.Equal(t, "approved", req.Msg.GetRequest().GetStatus())
	grants, err := st.Edge.AccessRequests.ListGrants(ctx, connect.NewRequest(&werbotv1.ListGrantsRequest{ResourceId: &resource, Active: true}))
	require.NoError(t, err)
	require.Len(t, grants.Msg.GetGrants(), 1)
	return grants.Msg.GetGrants()[0].GetId()
}

// requireTakenAway takes every access away and requires, within failoverMax after t0, that
// both gateways refuse a new session and that the open one ends.
func requireTakenAway(t *testing.T, accesses []aliceAccess, t0 time.Time) {
	t.Helper()
	for _, a := range accesses {
		within(t, t0, a.resource+" taken away", a.takeAway)
	}
	for _, a := range accesses {
		within(t, t0, a.resource+" refused", func(context.Context) error { return refusedOnBoth(a.resource) })
		select {
		case <-a.open.Done():
			t.Logf("%s closed %s after the promotion, or before", a.resource, time.Since(t0).Round(time.Millisecond))
		case <-time.After(failoverMax - time.Since(t0)):
			t.Errorf("the open session on %s goes on %s after the promotion", a.resource, failoverMax)
		}
	}
}

// refusedOnBoth returns nil when gw1 and gw2 deny alice a new session on resource.
func refusedOnBoth(resource string) error {
	for _, port := range []int{2201, 2202} {
		addr, err := st.port(context.Background(), "nginx", port)
		if err != nil {
			return err
		}
		c, err := st.dial(addr, "alice+"+resource)
		if err != nil {
			return err
		}
		out, code, err := run(c, "hostname")
		_ = c.Close()
		if err != nil || strings.TrimSpace(out) != "Access denied" || code != 1 {
			return fmt.Errorf("hostname on %s via :%d: %q, code %d, %v", resource, port, out, code, err)
		}
	}
	return nil
}
