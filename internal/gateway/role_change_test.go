package gateway

import (
	"net/http"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// setTeams applies a snapshot in which the resources "app" (type site) and
// "web" (type webapp) have config and the user is a member of teams.
func (e *httpEnv) setTeams(t *testing.T, config string, teams ...uuid.UUID) {
	t.Helper()
	s := testSnapshot(t, e.m, pipePolicies, nil, res{"rapp", "app", "site"}, res{"rweb", "web", "webapp"})
	s.Resources[0].ConfigJson, s.Resources[1].ConfigJson = []byte(config), []byte(config)
	m := &gatewayv1.Member{UserId: e.f.user.ID.String()}
	for _, id := range teams {
		m.TeamIds = append(m.TeamIds, id.String())
	}
	s.Members = []*gatewayv1.Member{m}
	pol, err := CompilePolicy(s)
	require.NoError(t, err)
	e.f.setPolicy(pol)
}

// The proxy puts the application role of the user into the headers of a preset
// that signs in by them when the session starts, so the session ends once the
// role is another one. A change that leaves the role, a preset that sends the
// role in the renewed JWT and another type keep it.
func TestRoleChangeEndsSession(t *testing.T) {
	ops, dev := uuid.New(), uuid.New()
	config := func(preset, rules string) string {
		return `{"upstream":"http://192.0.2.10:80","headerSsoAck":true,"preset":"` + preset + `","roleRules":[` + rules + `]}`
	}
	rule := func(team uuid.UUID, role string) string {
		return `{"teamId":"` + team.String() + `","role":"` + role + `"}`
	}
	teams := func(ids ...uuid.UUID) []uuid.UUID { return ids }
	admin := rule(ops, "Admin")
	proxy := config("grafana-proxy", admin)
	for _, tc := range []struct {
		name          string
		before, after string // the config
		had, has      []uuid.UUID
		ends          bool
	}{
		{"team left", proxy, proxy, teams(dev, ops), teams(dev), true},
		{"team joined", proxy, proxy, teams(dev), teams(dev, ops), true},
		{"rule changed", proxy, config("grafana-proxy", rule(ops, "Editor")), teams(ops), teams(ops), true},
		{"rule removed", proxy, config("grafana-proxy", ""), teams(ops), teams(ops), true},
		{"role without a default", config("netbox", rule(ops, "network")), config("netbox", rule(ops, "network")), teams(ops), nil, true},
		{"no change", proxy, proxy, teams(ops), teams(ops), false},
		{"another team", proxy, proxy, teams(ops), teams(dev, ops), false},
		{"rule of another team", proxy, config("grafana-proxy", rule(dev, "Editor")+","+admin), teams(ops), teams(ops), false},
		{"team left for one of the same role", config("grafana-proxy", admin+","+rule(dev, "Admin")), config("grafana-proxy", admin+","+rule(dev, "Admin")),
			teams(ops), teams(dev), false},
		{"preset without roles", config("gitea", ""), config("gitea", ""), teams(ops), nil, false},
		{"JWT preset", config("grafana", admin), config("grafana", rule(dev, "Editor")), teams(ops), teams(dev), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newHTTPEnv(t)
				e.m["rapp"] = uuid.New()
				e.setTeams(t, tc.before, tc.had...)
				startSweeper(t, e.p)
				app, other := e.openHTTP(t, "app"), e.openHTTP(t, "web")
				assert.ElementsMatch(t, tc.had, app.User.TeamIDs)

				e.setTeams(t, tc.after, tc.has...)
				ended := e.endedWith(app.ID)
				assert.Empty(t, e.endedWith(other.ID), "a session of another type stays")
				if !tc.ends {
					assert.Empty(t, ended)
					assert.Equal(t, http.StatusOK, getPath(app.HTTP.Handler, "/").Code)
					return
				}
				assert.Equal(t, []string{"access_revoked"}, ended)
				next := e.openHTTP(t, "app")
				assert.ElementsMatch(t, tc.has, next.User.TeamIDs, "a new session has the new teams")
				assert.Empty(t, e.endedWith(next.ID))
			})
		})
	}
}
