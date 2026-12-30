package orgdomain_test

import (
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/orgdomain"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestRPCDomains(t *testing.T) {
	s := newStand(t)
	h := orgdomain.NewHandler(s.svc)
	owner, member := ownerOf(t, s.a), as(t, s.a.ID, s.a.Member, principal.RoleMember)

	added, err := h.AddDomain(owner, connect.NewRequest(&werbotv1.AddDomainRequest{Domain: "ACME.example.test"}))
	require.NoError(t, err)
	d := added.Msg.GetDomain()
	assert.Equal(t, "acme.example.test", d.GetDomain())
	assert.Regexp(t, tokenRE, d.GetToken())
	assert.Nil(t, d.GetVerifiedAt(), "unset: not verified")
	assert.Nil(t, d.GetCheckedAt())
	assert.NotNil(t, d.GetCreatedAt())

	s.dns.publish("acme.example.test", "werbot-verify="+d.GetToken())
	verified, err := h.VerifyDomain(owner, connect.NewRequest(&werbotv1.VerifyDomainRequest{Id: d.GetId()}))
	require.NoError(t, err)
	assert.Equal(t, d.GetId(), verified.Msg.GetDomain().GetId())
	assert.NotNil(t, verified.Msg.GetDomain().GetVerifiedAt())
	assert.NotNil(t, verified.Msg.GetDomain().GetCheckedAt())

	list, err := h.ListDomains(owner, connect.NewRequest(&werbotv1.ListDomainsRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetDomains(), 2)

	for name, call := range map[string]func() error{
		"list": func() error {
			_, err := h.ListDomains(member, connect.NewRequest(&werbotv1.ListDomainsRequest{}))
			return err
		},
		"add": func() error {
			_, err := h.AddDomain(member, connect.NewRequest(&werbotv1.AddDomainRequest{Domain: "m.example.test"}))
			return err
		},
		"verify": func() error {
			_, err := h.VerifyDomain(member, connect.NewRequest(&werbotv1.VerifyDomainRequest{Id: d.GetId()}))
			return err
		},
		"delete": func() error {
			_, err := h.DeleteDomain(member, connect.NewRequest(&werbotv1.DeleteDomainRequest{Id: d.GetId()}))
			return err
		},
	} {
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(call()), name)
	}

	_, err = h.DeleteDomain(owner, connect.NewRequest(&werbotv1.DeleteDomainRequest{Id: "x"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = h.VerifyDomain(owner, connect.NewRequest(&werbotv1.VerifyDomainRequest{Id: "x"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = h.DeleteDomain(owner, connect.NewRequest(&werbotv1.DeleteDomainRequest{Id: d.GetId()}))
	require.NoError(t, err)
	_, err = h.DeleteDomain(owner, connect.NewRequest(&werbotv1.DeleteDomainRequest{Id: d.GetId()}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestDomainRequestRules(t *testing.T) {
	const id = "0190a000-0000-7000-8000-000000000001"
	assert.NoError(t, protovalidate.Validate(&werbotv1.AddDomainRequest{Domain: strings.Repeat("a", 253)}))
	assert.Error(t, protovalidate.Validate(&werbotv1.AddDomainRequest{Domain: strings.Repeat("a", 254)}))
	assert.NoError(t, protovalidate.Validate(&werbotv1.VerifyDomainRequest{Id: id}))
	assert.Error(t, protovalidate.Validate(&werbotv1.VerifyDomainRequest{Id: "x"}))
	assert.NoError(t, protovalidate.Validate(&werbotv1.DeleteDomainRequest{Id: id}))
	assert.Error(t, protovalidate.Validate(&werbotv1.DeleteDomainRequest{Id: "x"}))
}

// TestRPCMissingSince: a domain in a row of misses shows since when; one
// whose record is found shows none.
func TestRPCMissingSince(t *testing.T) {
	s := newStand(t)
	h := orgdomain.NewHandler(s.svc)
	owner := ownerOf(t, s.a)
	now := clock()
	list := func() *werbotv1.OrgDomain {
		res, err := h.ListDomains(owner, connect.NewRequest(&werbotv1.ListDomainsRequest{}))
		require.NoError(t, err)
		require.Len(t, res.Msg.GetDomains(), 1)
		return res.Msg.GetDomains()[0]
	}
	assert.Nil(t, list().GetMissingSince(), "control: no miss")
	s.state(t, s.a.DomainID, now, 2*day, 3*day)
	assert.Equal(t, now.Add(-3*day), list().GetMissingSince().AsTime().Local())
}
