package system_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/system"
)

// outboundRig are two organizations and a server that stands to its installation as s.
type outboundRig struct {
	marksDB
	a, b dbtest.Fixture
	held bool
	s    *system.Standing
	svc  *system.Service
}

func newOutboundRig(t *testing.T) *outboundRig {
	t.Helper()
	r := &outboundRig{marksDB: newMarksDB(t), held: true}
	r.a, r.b = dbtest.Seed(t, r.pool), dbtest.Seed(t, r.pool)
	_, err := r.sys.Exec(t.Context(), "DELETE FROM gateway_instance")
	require.NoError(t, err)
	r.s = &system.Standing{Held: system.HeldChanged, Unconfirmed: true, Since: time.Now().Add(-time.Hour).Truncate(time.Second),
		Recorded: system.Binding{Cluster: "7450000000000004711", Address: "werbot.example.test"}, Now: system.Binding{Cluster: "7450000000000004712", Address: "werbot.example.test:8443"},
		Changed: []string{"cluster", "address"}}
	r.svc = system.New(system.Config{Outbound: func() (bool, *system.Standing) { return r.held, r.s }, GatewaysLeft: r.inst.GatewaysLeft})
	return r
}

// as asks for the features as p, after edit.
func (r *outboundRig) as(t *testing.T, p principal.Principal, edit func(*principal.Principal)) *werbotv1.Outbound {
	t.Helper()
	if edit != nil {
		edit(&p)
	}
	f, err := getFeatures(principal.With(t.Context(), p), r.svc)
	require.NoError(t, err)
	return f.GetOutbound()
}

// instance adds a gateway on another host to org whose certificate ends in ends.
func (r *outboundRig) instance(t *testing.T, org uuid.UUID, name string, ends time.Duration) time.Time {
	t.Helper()
	at := time.Now().Add(ends).Truncate(time.Second)
	_, err := r.sys.Exec(t.Context(), "UPDATE gateway_instance SET cert_expires_at = $2 WHERE id = $1",
		dbtest.Instance(t, r.pool, org, dbtest.Gateway(t, r.pool, org, name)), at)
	require.NoError(t, err)
	return at
}

func instanceAdmin(p *principal.Principal) { p.InstanceAdmin = true }

// TestGetFeaturesOutbound: everybody learns that the server is stopped, the owner and
// the admin of an organization when its own gateways are lost, an instance admin the rest.
func TestGetFeaturesOutbound(t *testing.T) {
	r := newOutboundRig(t)
	owner, member := r.a.Principal(r.a.OwnerID), r.a.Principal(r.a.MemberID)
	admin := member
	admin.Role = principal.RoleAdmin
	stopped := &werbotv1.Outbound{Stopped: true}
	requireSame := func(want, got *werbotv1.Outbound) {
		t.Helper()
		require.True(t, proto.Equal(want, got), "want %v, got %v", want, got)
	}
	requireSame(stopped, r.as(t, owner, nil))

	first := r.instance(t, r.b.OrgID, "b-first", time.Hour)
	requireSame(stopped, r.as(t, owner, nil)) // the gateways of others do not count
	own := r.instance(t, r.a.OrgID, "a-own", 3*time.Hour)
	r.instance(t, r.a.OrgID, "a-ended", -time.Minute)
	r.instance(t, r.b.OrgID, "b-ended", -time.Minute)

	for name, p := range map[string]principal.Principal{"owner": owner, "admin": admin} {
		o := r.as(t, p, nil)
		assert.True(t, own.Equal(o.GetGateways().GetUntil().AsTime()), name)
		assert.EqualValues(t, 1, o.GetGateways().GetExpired(), name)
		assert.False(t, o.GetGateways().GetHostChanged(), "only the port has changed")
		assert.Nil(t, o.GetInstallation(), name)
	}
	requireSame(stopped, r.as(t, member, nil))
	support := uuid.New()
	requireSame(stopped, r.as(t, admin, func(p *principal.Principal) { p.SupportRequestID = &support }))

	o := r.as(t, member, instanceAdmin)
	assert.Nil(t, o.GetGateways(), "not a manager of the organization")
	in := o.GetInstallation()
	assert.Equal(t, "changed", in.GetReason())
	assert.True(t, in.GetUnconfirmed())
	assert.Equal(t, []string{"cluster", "address"}, in.GetChanged())
	assert.Equal(t, "werbot.example.test:8443", in.GetAddress())
	assert.Equal(t, "werbot.example.test", in.GetConfirmedAddress())
	assert.False(t, in.GetClusterUnchecked())
	assert.True(t, r.s.Since.Equal(in.GetStoppedSince().AsTime()))
	assert.True(t, first.Equal(in.GetGateways().GetUntil().AsTime()), "of all organizations")
	assert.EqualValues(t, 2, in.GetGateways().GetExpired())
	assert.NotContains(t, o.String(), "745000000000000471", "no cluster number")

	r.s.Now.Address = "other.example.test"
	assert.True(t, r.as(t, owner, nil).GetGateways().GetHostChanged())
	assert.True(t, r.as(t, member, instanceAdmin).GetInstallation().GetGateways().GetHostChanged())
}

// TestGetFeaturesOutboundActs: of a server that acts only an instance admin learns
// something, its address and whether the cluster number is unread.
func TestGetFeaturesOutboundActs(t *testing.T) {
	r := newOutboundRig(t)
	r.held = false
	now := system.Binding{Address: "werbot.example.test"}
	r.s = &system.Standing{Recorded: now, Now: now, ClusterUnread: true}
	r.instance(t, r.a.OrgID, "edge", time.Hour)
	owner := r.a.Principal(r.a.OwnerID)
	assert.True(t, proto.Equal(&werbotv1.Outbound{}, r.as(t, owner, nil)))
	want := &werbotv1.Outbound{Installation: &werbotv1.Installation{Address: "werbot.example.test", ClusterUnchecked: true}}
	assert.True(t, proto.Equal(want, r.as(t, owner, instanceAdmin)))

	f, err := getFeatures(principal.With(context.Background(), owner), system.New(system.Config{}))
	require.NoError(t, err)
	assert.Nil(t, f.GetOutbound())
	r.held, r.s = true, nil
	assert.True(t, proto.Equal(&werbotv1.Outbound{Stopped: true}, r.as(t, owner, instanceAdmin)), "nobody compared")
}
