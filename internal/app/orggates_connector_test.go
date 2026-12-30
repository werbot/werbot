package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/sso"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// orgConnector is a login connector with one identity provider per
// organization, which signs up whoever it vouches for: the login of the form,
// or the query parameter "user" of the callback.
type orgConnector struct {
	idps     map[uuid.UUID]uuid.UUID // the provider of each organization
	links    []sdk.ExternalLink
	answered atomic.Int32 // Finish and Password that vouched for a user
}

func (*orgConnector) Kind() string         { return "orgidp" }
func (*orgConnector) Feature() sdk.Feature { return sdk.FeatureSAML }

func (c *orgConnector) List(_ context.Context, orgID uuid.UUID) ([]sdk.IdPInfo, error) {
	return []sdk.IdPInfo{{ID: c.idps[orgID], Name: "Corp", Password: true}}, nil
}

func (*orgConnector) Begin(_ context.Context, _ uuid.UUID, w http.ResponseWriter, r *http.Request) error {
	http.Redirect(w, r, "https://idp.example.test/", http.StatusFound)
	return nil
}

func (c *orgConnector) vouch(idpID uuid.UUID, user string) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	for org, id := range c.idps {
		if id == idpID {
			c.answered.Add(1)
			return sdk.IdPRef{OrgID: org, IdPID: id, AllowSignup: true,
				Lookup: func(context.Context, string) (uuid.UUID, bool, error) { return uuid.Nil, false, nil },
				Link:   func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }}, sdk.ExternalIdentity{Subject: user, Email: user + "@corp.example.test", EmailVerified: true}, nil
		}
	}
	return sdk.IdPRef{}, sdk.ExternalIdentity{}, sdk.ErrNotFound
}

func (c *orgConnector) Finish(_ context.Context, r *http.Request) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	return c.vouch(uuid.MustParse(r.URL.Query().Get("idp")), r.URL.Query().Get("user"))
}

func (c *orgConnector) Password(_ context.Context, idpID uuid.UUID, login, password string) (sdk.IdPRef, sdk.ExternalIdentity, error) {
	if password != "right" {
		return sdk.IdPRef{}, sdk.ExternalIdentity{}, sdk.ErrInvalidCredentials
	}
	return c.vouch(idpID, login)
}

func (*orgConnector) Recheck(context.Context, uuid.UUID, string) (sdk.RecheckResult, error) {
	return sdk.RecheckResult{Active: false}, nil
}

func (c *orgConnector) StaleLinks(context.Context, time.Duration, int) ([]sdk.ExternalLink, error) {
	return c.links, nil
}

// TestConnectorFollowsOrgPlan: a provider of A lists, signs in by redirect
// and by form and rechecks its users; one of B, whose plan lacks the
// function, does nothing, and nobody becomes a member of B through it.
func TestConnectorFollowsOrgPlan(t *testing.T) {
	r := startHookRig(t)
	h := sso.Handler(r.s.Identity, r.pool, r.s.OIDC)
	members := func(f dbtest.Fixture) (n int) {
		require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT count(*) FROM membership WHERE org_id = $1", f.OrgID).Scan(&n))
		return n
	}
	enabled := func(f dbtest.Fixture) (on bool) {
		require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT disabled_at IS NULL FROM membership WHERE org_id = $1 AND user_id = $2",
			f.OrgID, f.OtherMemberID).Scan(&on))
		return on
	}
	redirect := func(f dbtest.Fixture, user string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			"/api/sso/orgidp/callback?idp="+r.conn.idps[f.OrgID].String()+"&user="+user, nil))
		require.Equal(t, http.StatusFound, rec.Code)
		return rec.Header().Get("Location")
	}
	form := func(f dbtest.Fixture, user, password string) (identity.LoginResult, error) {
		return r.s.Identity.LoginExternal(t.Context(), r.conn.idps[f.OrgID], user, password, "ua")
	}
	audits := func() (n int) {
		require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event").Scan(&n))
		return n
	}
	before := [2]int{members(r.a), members(r.b)}

	listed := func(f dbtest.Fixture) (kinds []string) {
		ms, err := r.s.Identity.LoginProviders(principal.With(t.Context(), f.Principal(f.OwnerID)))
		require.NoError(t, err)
		for _, m := range ms {
			kinds = append(kinds, m.IdPKind)
		}
		return kinds
	}
	assert.Equal(t, []string{"orgidp"}, listed(r.a), "positive control: A")
	assert.Empty(t, listed(r.b), "B")

	assert.Equal(t, "/", redirect(r.a, "ann"), "positive control: A by redirect")
	res, err := form(r.a, "abe", "right")
	require.NoError(t, err, "positive control: A by form")
	assert.NotEmpty(t, res.Token)
	assert.Equal(t, before[0]+2, members(r.a))

	assert.Equal(t, "/login?error=sso", redirect(r.b, "ben"))
	events := audits()
	_, wrong := form(r.b, "bea", "wrong")
	require.ErrorIs(t, wrong, apperr.ErrUnauthenticated)
	res, err = form(r.b, "bea", "right")
	assert.Equal(t, wrong, err, "the form does not tell a right password from a wrong one")
	assert.Zero(t, res)
	assert.Equal(t, events, audits())
	_, err = form(r.a, "abe", "wrong")
	assert.Equal(t, wrong, err, "nor a provider of A from one of B")
	assert.EqualValues(t, 4, r.conn.answered.Load(), "the provider of B vouched for both users")
	assert.Equal(t, before[1], members(r.b))
	var users int
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT count(*) FROM users WHERE email LIKE 'be%@corp.example.test'").Scan(&users))
	assert.Zero(t, users)

	for _, f := range []dbtest.Fixture{r.a, r.b} {
		r.conn.links = append(r.conn.links, sdk.ExternalLink{Ref: sdk.IdPRef{OrgID: f.OrgID, IdPID: r.conn.idps[f.OrgID]}, UserID: f.OtherMemberID, Subject: "x"})
	}
	require.NoError(t, r.s.Identity.RecheckConnectors(t.Context(), time.Hour, 10))
	assert.False(t, enabled(r.a), "positive control: the provider of A reports its user inactive")
	assert.True(t, enabled(r.b), "the user of B is not rechecked")
}
