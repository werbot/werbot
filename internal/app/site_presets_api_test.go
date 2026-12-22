package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// app.open over mountApps records header_sso_unverified from the config and
// the kind of the primary credential, never a credential value.
func TestAppOpenAuditHeaderSSO(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	a := s.appOrg(t)
	var gw uuid.UUID
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT gateway_id FROM resource WHERE id = $1", a.site).Scan(&gw))
	site := func(name string, cfg *sitev1.Config) uuid.UUID {
		t.Helper()
		cfg.Upstream = "http://upstream.example.test:8080"
		r, err := s.d.Inventory.Create(a.ctx, a.org, inventory.CreateInput{Name: name, Type: "site", GatewayID: &gw, Config: cfg})
		require.NoError(t, err)
		return r.ID
	}
	gitea := site("gitea", &sitev1.Config{Preset: "gitea", HeaderSsoAck: true})
	pgadmin := site("pgadmin", &sitev1.Config{Preset: "pgadmin", HeaderSsoAck: true})
	for _, id := range []uuid.UUID{a.site, gitea, pgadmin} {
		s.bind(a.ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: a.uid.String(), ResourceId: id.String()})
	}

	mux := http.NewServeMux()
	mountApps(mux, s.d, nil, nil, connect.WithInterceptors(validate.NewInterceptor()))
	p := principal.Principal{UserID: a.uid, OrgID: a.org, Role: "owner", AuthMethod: principal.AuthMethodCookie, SessionID: a.session}
	srv := httptest.NewServer(clientip.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(principal.With(r.Context(), p)))
	})))
	t.Cleanup(srv.Close)
	c := werbotv1connect.NewAppServiceClient(srv.Client(), srv.URL)
	audit := func(resource uuid.UUID) (data string) {
		t.Helper()
		_, code := openApp(c, "", resource.String())
		require.Zero(t, code)
		require.NoError(t, s.pool.QueryRow(context.Background(),
			"SELECT data::text FROM audit_event WHERE action = 'app.open' AND target_id = $1 ORDER BY id DESC LIMIT 1", resource.String()).Scan(&data))
		return data
	}
	plain := func(id uuid.UUID) string { return `{"resource_id": "` + id.String() + `"}` }
	flagged := func(id uuid.UUID) string {
		return `{"resource_id": "` + id.String() + `", "header_sso_unverified": true}`
	}

	assert.JSONEq(t, plain(a.site), audit(a.site), "a site without a preset")
	assert.JSONEq(t, flagged(gitea), audit(gitea))
	assert.JSONEq(t, flagged(pgadmin), audit(pgadmin), "no shared secret yet")
	require.NoError(t, s.d.Credential.Set(a.ctx, a.org, pgadmin, credential.SlotPrimary, connector.CredentialHeaders,
		[]byte(`{"X-Pgadmin-Webserver-Secret":"rt-k2-secret"}`)))
	got := audit(pgadmin)
	assert.NotContains(t, got, "header_sso_unverified", "the shared secret verifies the header")
	var leaked int
	require.NoError(t, s.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM audit_event WHERE strpos(data::text, 'rt-k2-secret') > 0").Scan(&leaked))
	assert.Zero(t, leaked)
	assert.False(t, strings.Contains(got, "rt-k2-secret"))
}

// The assertion of a jwt preset carries the role of the user's teams in the
// preset's claim, also with jwt off; a preset without roles has none.
func TestAssertionRoleClaim(t *testing.T) {
	s := newAppsStage(t)
	ops := dbtest.Team(t, s.pool, s.f.OrgID, s.f.MemberID)
	others := dbtest.Team(t, s.pool, s.f.OrgID, s.f.OtherMemberID)
	admins := func(team uuid.UUID) []*sitev1.RoleRule {
		return []*sitev1.RoleRule{{TeamId: team.String(), Role: "Admin"}}
	}
	const up = "http://upstream.example.test:8080"
	claims := func(name string, cfg *sitev1.Config) map[string]any {
		t.Helper()
		cfg.Upstream = up
		id, _ := s.siteSession(t, s.siteRes(t, name, cfg), false)
		sec, _, err := s.refresh(s.gw(), id)
		require.NoError(t, err)
		return s.claims(t, sec.Value)
	}

	assert.Equal(t, "Admin", claims("graf-ops", &sitev1.Config{Preset: "grafana", RoleRules: admins(ops)})["role"], "jwt off in the config")
	assert.Equal(t, "Viewer", claims("graf-other", &sitev1.Config{Preset: "grafana", Jwt: true, RoleRules: admins(others)})["role"])
	assert.NotContains(t, claims("prom", &sitev1.Config{Preset: "prometheus", Jwt: true}), "role")
	assert.NotContains(t, claims("plain", &sitev1.Config{Jwt: true}), "role")

	// an agent acts with the role of its sponsor
	graf := s.siteRes(t, "graf-agent", &sitev1.Config{Upstream: up, Preset: "grafana", RoleRules: admins(ops)})
	cli := s.certIdentity(t, s.f.MemberID).CLISessionID
	agent, run := s.run(t, s.f.MemberID, "a1", 10)
	ref, err := s.d.Apps.RedeemToken(context.Background(), s.gw(), graf,
		s.accessToken(t, s.f.OrgID, s.f.MemberID, cli, agentClaims(agent, run)))
	require.NoError(t, err)
	st := s.httpStart(s.f.MemberID, ref.ID)
	st.ResourceID, st.AgentRunID = graf, &run
	id, err := s.d.Sessions.Start(context.Background(), st)
	require.NoError(t, err)
	sec, _, err := s.refresh(s.gw(), id)
	require.NoError(t, err)
	c := s.claims(t, sec.Value)
	assert.Equal(t, agent.String(), c["agent"])
	assert.Equal(t, run.String(), c["run"])
	assert.Equal(t, "Admin", c["role"])
}
