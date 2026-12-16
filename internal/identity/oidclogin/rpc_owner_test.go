package oidclogin

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// An admin could sign in as an owner through an identity provider it set up,
// so only an owner changes them; an admin still reads them.
func TestIdentityProviderOwnerOnly(t *testing.T) {
	s := newStand(t)
	h := NewIdentityProviderHandler(s.store, s.cfg)
	owner := principal.With(context.Background(), principal.Principal{OrgID: s.org,
		UserID: dbtest.User(t, s.pool, s.org, principal.RoleOwner), Role: principal.RoleOwner})
	admin := principal.With(context.Background(), s.admin)
	create := func(name string) *werbotv1.CreateIdentityProviderRequest {
		return &werbotv1.CreateIdentityProviderRequest{Name: name, Issuer: "https://okta.test", ClientId: "c1", ClientSecret: "s1", Enabled: true}
	}
	update := func(id, clientID string) *werbotv1.UpdateIdentityProviderRequest {
		return &werbotv1.UpdateIdentityProviderRequest{Id: id, Name: "okta", Issuer: "https://okta.test", ClientId: clientID, ClientSecret: "s2"}
	}

	// state is what a refused call must leave as it was: the rows of the
	// organization's providers and the identity provider audit events.
	state := func() (rows []string, events int) {
		idps, err := s.store.List(context.Background(), s.admin)
		require.NoError(t, err)
		for _, idp := range idps {
			rows = append(rows, idp.ID.String()+" "+idp.Name+" "+idp.ClientID)
		}
		require.NoError(t, s.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM audit_event WHERE org_id = $1 AND action LIKE 'idp.%'`, s.org).Scan(&events))
		return rows, events
	}
	refused := func(name string, call func() error) {
		t.Helper()
		rows, events := state()
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(call()), name)
		after, afterEvents := state()
		assert.Equal(t, rows, after, "%s writes nothing", name)
		assert.Equal(t, events, afterEvents, "%s writes no audit event", name)
	}

	res, err := h.CreateIdentityProvider(owner, connect.NewRequest(create("okta")))
	require.NoError(t, err, "an owner creates a provider")
	id := res.Msg.GetIdentityProvider().GetId()
	refused("admin create", func() error {
		_, err := h.CreateIdentityProvider(admin, connect.NewRequest(create("admin-okta")))
		return err
	})

	_, err = h.UpdateIdentityProvider(owner, connect.NewRequest(update(id, "c2")))
	require.NoError(t, err, "an owner updates a provider")
	refused("admin update", func() error {
		_, err := h.UpdateIdentityProvider(admin, connect.NewRequest(update(id, "c3")))
		return err
	})

	_, err = h.DeleteIdentityProvider(owner, connect.NewRequest(&werbotv1.DeleteIdentityProviderRequest{Id: s.idp.ID.String()}))
	require.NoError(t, err, "an owner deletes a provider")
	refused("admin delete", func() error {
		_, err := h.DeleteIdentityProvider(admin, connect.NewRequest(&werbotv1.DeleteIdentityProviderRequest{Id: id}))
		return err
	})

	list, err := h.ListIdentityProviders(admin, connect.NewRequest(&werbotv1.ListIdentityProvidersRequest{}))
	require.NoError(t, err, "an admin lists providers")
	require.Len(t, list.Msg.GetIdentityProviders(), 1)
	assert.Equal(t, id, list.Msg.GetIdentityProviders()[0].GetId())
	got, err := h.GetIdentityProvider(admin, connect.NewRequest(&werbotv1.GetIdentityProviderRequest{Id: id}))
	require.NoError(t, err, "an admin reads a provider")
	assert.Equal(t, "c2", got.Msg.GetIdentityProvider().GetClientId(), "the owner's update stays")
	_, err = s.store.Get(context.Background(), uuid.MustParse(id))
	require.NoError(t, err, "the refused delete left the provider")
}
