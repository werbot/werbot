package app

import (
	"net"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestDomainLookupsOffInTests: the server of a test asks no DNS: every
// domain challenge is answered as not found in the process.
func TestDomainLookupsOffInTests(t *testing.T) {
	// Compared first: a call of the real resolver would ask DNS.
	require.Equal(t, reflect.ValueOf(noTXT).Pointer(), reflect.ValueOf(lookupTXT).Pointer(), "the lookup of this process is noTXT")
	recs, err := lookupTXT(t.Context(), "_werbot-challenge.acme.example.test.")
	require.Empty(t, recs)
	var dnsErr *net.DNSError
	require.ErrorAs(t, err, &dnsErr)
	require.Equal(t, "domain lookups are off", dnsErr.Err)
	require.True(t, dnsErr.IsNotFound)
}

// TestListInstanceAudit: the instance admin reads the events of the
// installation, the license changes included, and only them; no organization
// sees them in its own audit log.
func TestListInstanceAudit(t *testing.T) {
	pool, url := dbtest.New(t)
	r := startLicensed(t, url)
	admin, ctx := ownerOf(t, r.api), t.Context()
	inst, lic := werbotv1connect.NewInstanceServiceClient(admin, r.api), werbotv1connect.NewLicenseServiceClient(admin, r.api)
	start := time.Now().Add(-time.Minute)
	_, err := lic.SetLicense(ctx, connect.NewRequest(&werbotv1.SetLicenseRequest{Token: signLicense(t, dbtest.SystemPool(t, pool), []string{"saml"}, time.Now().AddDate(1, 0, 0))}))
	require.NoError(t, err)
	_, err = lic.DeleteLicense(ctx, connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
	require.NoError(t, err)
	_, err = werbotv1connect.NewOrganizationServiceClient(admin, r.api).CreateOrganization(ctx,
		connect.NewRequest(&werbotv1.CreateOrganizationRequest{Name: "Second"}))
	require.NoError(t, err)

	list := func(req *werbotv1.ListInstanceAuditRequest) (actions []string, next int32) {
		t.Helper()
		res, err := inst.ListInstanceAudit(ctx, connect.NewRequest(req))
		require.NoError(t, err)
		for _, e := range res.Msg.GetEvents() {
			actions = append(actions, e.GetAction())
			assert.Equal(t, ownerSetup.Login, e.GetActorLogin(), e.GetAction())
		}
		return actions, res.Msg.GetNextPage()
	}
	for name, tc := range map[string]struct {
		req  *werbotv1.ListInstanceAuditRequest
		want []string
		next int32
	}{
		"all":    {&werbotv1.ListInstanceAuditRequest{}, []string{"instance.org.create", "license.delete", "license.set"}, 0},
		"action": {&werbotv1.ListInstanceAuditRequest{Action: "license"}, []string{"license.delete", "license.set"}, 0},
		"page 1": {&werbotv1.ListInstanceAuditRequest{PageSize: 2}, []string{"instance.org.create", "license.delete"}, 2},
		"page 2": {&werbotv1.ListInstanceAuditRequest{PageSize: 2, Page: 2}, []string{"license.set"}, 0},
		"from":   {&werbotv1.ListInstanceAuditRequest{From: timestamppb.New(time.Now().Add(time.Minute))}, nil, 0},
		"to":     {&werbotv1.ListInstanceAuditRequest{To: timestamppb.New(start)}, nil, 0},
	} {
		actions, next := list(tc.req)
		assert.Equal(t, tc.want, actions, name)
		assert.Equal(t, tc.next, next, name)
	}
	for name, req := range map[string]*werbotv1.ListInstanceAuditRequest{
		"from out of range": {From: &timestamppb.Timestamp{Nanos: -1}},
		"to out of range":   {To: &timestamppb.Timestamp{Nanos: -1}},
	} {
		_, err := inst.ListInstanceAudit(ctx, connect.NewRequest(req))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
	}

	own, err := werbotv1connect.NewAuditServiceClient(admin, r.api).ListEvents(ctx, connect.NewRequest(&werbotv1.ListEventsRequest{}))
	require.NoError(t, err)
	require.NotEmpty(t, own.Msg.GetEvents(), "control: the organization's own events")
	for _, e := range own.Msg.GetEvents() {
		assert.NotRegexp(t, "^(instance|license)", e.GetAction())
	}
}
