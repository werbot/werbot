package identity

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestListCAsCreatesNothingForSupport: support gets an empty list from a customer without
// certificate authorities and makes none, and not the key of the installation either,
// although it is an admin of it. An owner makes them, and then support reads them.
func TestListCAsCreatesNothingForSupport(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	dbtest.Unchanged(t, s.pool, s.home)
	h := NewCAHandler(s.svc)
	list := func(org, user uuid.UUID) []string {
		t.Helper()
		ctx := principal.With(t.Context(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, user, org)))
		res, err := h.ListCAs(ctx, connect.NewRequest(&werbotv1.ListCAsRequest{}))
		require.NoError(t, err)
		purposes := []string{}
		for _, ca := range res.Msg.GetCas() {
			purposes = append(purposes, ca.GetPurpose())
		}
		return purposes
	}
	stored := func() (n int) {
		t.Helper()
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT count(*) FROM org_ca WHERE org_id = $1", s.customer).Scan(&n))
		return n
	}
	assert.Empty(t, list(s.customer, s.staff))
	assert.Zero(t, stored())

	made := []string{CAPurposeUser, CAPurposeTarget, CAPurposeHost}
	assert.Equal(t, made, list(s.customer, s.olga), "control: an owner makes them")
	assert.Equal(t, 3, stored())
	assert.Equal(t, made, list(s.customer, s.staff))
	s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", s.olga)
	assert.Equal(t, append(made, CAPurposeOAuth), list(s.customer, s.olga), "control: an admin of the installation gets its key")
}

// TestSupportHidesAddresses: of the address of the LLM support reads the scheme, host
// and port. An owner and an admin of the customer read all of it.
func TestSupportHidesAddresses(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	const address = "https://llm.example.test:8443/account/token/v1"
	owner := sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.olga, s.customer))
	_, err := s.svc.UpdateSettings(t.Context(), owner, OrgSettings{LLMBaseURL: address}, []string{"llm_base_url"})
	require.NoError(t, err)
	admin := seedUser(t, s.pool, s.customer, "adam", principal.RoleAdmin)
	for user, want := range map[uuid.UUID]string{s.olga: address, admin: address, s.staff: "https://llm.example.test:8443"} {
		p := sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, user, s.customer))
		res, err := NewHandler(s.svc).GetSettings(principal.With(t.Context(), p), connect.NewRequest(&werbotv1.GetSettingsRequest{}))
		require.NoError(t, err)
		assert.Equal(t, want, res.Msg.GetSettings().GetLlmBaseUrl(), p.Role)
	}
}
