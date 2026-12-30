package gateway

import (
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setConfigs applies a snapshot of the resources "app" (type site) and "web"
// (type webapp) with these configs.
func (e *httpEnv) setConfigs(t *testing.T, app, web string) {
	t.Helper()
	s := testSnapshot(t, e.m, pipePolicies, nil, res{"rapp", "app", "site"}, res{"rweb", "web", "webapp"})
	s.Resources[0].ConfigJson, s.Resources[1].ConfigJson = []byte(app), []byte(web)
	pol, err := CompilePolicy(s)
	require.NoError(t, err)
	e.f.setPolicy(pol)
}

// openHTTP opens and runs a session of the resource name.
func (e *httpEnv) openHTTP(t *testing.T, name string) *Session {
	t.Helper()
	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
		return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.m["r"+name]}, nil
	}
	s, err := e.p.Open(t.Context(), e.req(name))
	require.NoError(t, err)
	e.run(t, s)
	require.Equal(t, http.StatusOK, getPath(s.HTTP.Handler, "/").Code, "positive control: the session serves requests")
	return s
}

// A session reads the preset of its resource when it starts, so it ends once
// the snapshot has another one, and the next session has the new preset. Any
// other setting keeps the session, and so does every change of another type.
func TestPresetChangeEndsSession(t *testing.T) {
	const plain, cloud, web = `{"upstream":"http://192.0.2.10:80"}`, `{"upstream":"http://192.0.2.10:80","preset":"digitalocean"}`, `{"path":"/a"}`
	for _, tc := range []struct {
		name          string
		before, after string // the config of "app"
		ends          bool
	}{
		{"set", plain, cloud, true},
		{"changed", cloud, `{"upstream":"http://192.0.2.10:80","preset":"hetzner"}`, true},
		{"removed", cloud, plain, true},
		{"another setting", plain, `{"upstream":"http://192.0.2.10:80","logBodies":true}`, false},
		{"another setting under a preset", cloud, `{"preset": "digitalocean", "upstream":"http://192.0.2.11:80"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newHTTPEnv(t)
				e.m["rapp"] = uuid.New()
				e.setConfigs(t, tc.before, web)
				startSweeper(t, e.p)
				app, other := e.openHTTP(t, "app"), e.openHTTP(t, "web")

				e.setConfigs(t, tc.after, `{"path":"/b"}`)
				ended := e.endedWith(app.ID)
				assert.Empty(t, e.endedWith(other.ID), "a session of another type stays")
				assert.Equal(t, http.StatusOK, getPath(other.HTTP.Handler, "/").Code)
				if !tc.ends {
					assert.Empty(t, ended)
					assert.Equal(t, http.StatusOK, getPath(app.HTTP.Handler, "/").Code)
					return
				}
				assert.Equal(t, []string{"access_revoked"}, ended)
				assert.Equal(t, http.StatusServiceUnavailable, getPath(app.HTTP.Handler, "/").Code, "the next request is refused")
				next := e.openHTTP(t, "app")
				assert.JSONEq(t, tc.after, string(next.Resource.Config), "a new session has the new preset")
				assert.Empty(t, e.endedWith(next.ID))
			})
		})
	}
}
