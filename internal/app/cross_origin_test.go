package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

var crossSite = map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://other.example.test"}

// postAs sends POST url with the headers hdr and the JSON object "{}",
// and follows no redirect.
func postAs(t *testing.T, url string, hdr map[string]string) ssoReply {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := hc.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return ssoReply{code: res.StatusCode, location: res.Header.Get("Location"), body: string(body)}
}

// TestServeCrossOrigin: werbot server refuses a changing request of another
// origin before it reaches a service, and takes one of its own origins: the
// host it is called on, WERBOT_PUBLIC_URL and WERBOT_WEB_URL, whose path,
// letter case and default port do not matter.
func TestServeCrossOrigin(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t), PublicURL: "https://api.example.test", WebURL: "https://UI.example.test:443/app"}
	startServe(t, cfg, pool, nil, nil, slog.New(slog.DiscardHandler))
	base := "http://" + cfg.HTTPAddr
	const getVersion = "/werbot.v1.SystemService/GetVersion"
	for _, c := range []struct {
		name string
		hdr  map[string]string
		code int
	}{
		{"no browser", nil, http.StatusOK},
		{"same origin", map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusOK},
		{"own host", map[string]string{"Origin": base}, http.StatusOK},
		{"public URL", map[string]string{"Origin": "https://api.example.test"}, http.StatusOK},
		{"web URL", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://ui.example.test"}, http.StatusOK},
		{"cross-site", crossSite, http.StatusForbidden},
		{"foreign Origin", map[string]string{"Origin": "https://other.example.test"}, http.StatusForbidden},
		{"web host over http", map[string]string{"Origin": "http://ui.example.test"}, http.StatusForbidden},
	} {
		res := postAs(t, base+getVersion, c.hdr)
		assert.Equal(t, c.code, res.code, c.name+": "+res.body)
	}

	// The OAuth endpoints of the CLI take its requests, which carry no browser header.
	const device = "/oauth/device_authorization?client_id=werbot-cli&scope=offline_access"
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	res := postAs(t, base+device, form)
	assert.Equal(t, http.StatusOK, res.code, res.body)
	form["Sec-Fetch-Site"] = "cross-site"
	res = postAs(t, base+device, form)
	assert.Equal(t, http.StatusForbidden, res.code, res.body)
}

// TestCrossOriginModuleRoutes: the module routes that other servers call
// (SCIM, SSF and the chat and ticket webhooks) take requests without browser
// headers and with those of another site.
func TestCrossOriginModuleRoutes(t *testing.T) {
	pool, _ := dbtest.New(t)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	routes := map[string]string{"scim": "/api/ee/scim/v2/", "ssf": "/api/ee/ssf/", "teams": "/api/ee/teams/messages",
		"telegram": "/api/ee/telegram/webhook/", "itsm": "/api/ee/itsm/jira/webhook/"}
	var mods []sdk.Module
	for name, path := range routes {
		mods = append(mods, sdk.Module{Name: name, Features: []sdk.Feature{sdk.FeatureSCIM},
			Init: func(_ context.Context, h sdk.Host) error { h.Handle(path, ok); return nil }})
	}
	storeLicense(t, pool, []string{"scim"}, time.Now().AddDate(1, 0, 0))
	cfg := config.Config{HTTPAddr: freeAddr(t)}
	startServeKeys(t, cfg, pool, mods, nil, slog.New(slog.DiscardHandler), testLicenseKeys)
	for name, path := range routes {
		for _, hdr := range []map[string]string{nil, crossSite} {
			res := postAs(t, "http://"+cfg.HTTPAddr+path, hdr)
			assert.Equal(t, http.StatusAccepted, res.code, name+": "+res.body)
		}
	}
}

// TestSAMLCallbackThroughCrossOrigin: the identity provider's page posts its
// answer from its own site; the callback signs the user in. The same headers
// on an RPC are refused and change nothing.
func TestSAMLCallbackThroughCrossOrigin(t *testing.T) {
	pool, _ := dbtest.New(t)
	saml := &ssoConnector{kind: "saml", feature: sdk.FeatureSAML, idp: uuid.New(), pool: pool, sys: dbtest.SystemPool(t, pool)}
	mods := []sdk.Module{{Name: "ssotest", Features: []sdk.Feature{sdk.FeatureSAML},
		Init: func(_ context.Context, h sdk.Host) error { h.AddAuthConnector(saml); return nil }}}
	storeLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))
	cfg := config.Config{HTTPAddr: freeAddr(t), WebEmbedded: true}
	startServeKeys(t, cfg, pool, mods, fstest.MapFS{}, slog.New(slog.DiscardHandler), testLicenseKeys)
	base := "http://" + cfg.HTTPAddr
	auth := werbotv1connect.NewAuthServiceClient(http.DefaultClient, base)
	_, err := auth.Setup(context.Background(), connect.NewRequest(ownerSetup))
	require.NoError(t, err)

	for i, hdr := range []map[string]string{{"Sec-Fetch-Site": "same-origin"}, crossSite, {"Sec-Fetch-Site": "cross-site", "Origin": "null"}} {
		res := postAs(t, base+"/api/sso/saml/callback", hdr)
		assert.Equal(t, http.StatusFound, res.code, res.body)
		assert.Equal(t, "/", res.location)
		assert.Equal(t, i+1, samlLogins(t, pool))
	}

	login := connect.NewRequest(&werbotv1.LoginRequest{Email: ownerSetup.GetEmail(), Password: ownerSetup.GetPassword()})
	res, err := auth.Login(context.Background(), login)
	require.NoError(t, err)
	assert.NotEmpty(t, res.Header().Get("Set-Cookie"), "a client that is no browser signs in")
	login = connect.NewRequest(login.Msg)
	for k, v := range crossSite {
		login.Header().Set(k, v)
	}
	res, err = auth.Login(context.Background(), login)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.Nil(t, res, "no session")
}

// TestMCPGuardUnchanged: /mcp stays outside the cross-origin protection and
// answers with its own checks only.
func TestMCPGuardUnchanged(t *testing.T) {
	pool, _ := dbtest.New(t)
	cfg := config.Config{HTTPAddr: freeAddr(t)}
	startServe(t, cfg, pool, nil, nil, slog.New(slog.DiscardHandler))
	url := "http://" + cfg.HTTPAddr + "/mcp"
	for _, c := range []struct {
		name string
		hdr  map[string]string
		code int
		body string
	}{
		{"no browser", nil, http.StatusUnauthorized, "Unauthorized\n"},
		{"own origin", map[string]string{"Origin": testPublicURL}, http.StatusUnauthorized, "Unauthorized\n"},
		{"cross-site without Origin", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusUnauthorized, "Unauthorized\n"},
		{"foreign Origin", crossSite, http.StatusForbidden, "origin not allowed\n"},
	} {
		res := postAs(t, url, c.hdr)
		assert.Equal(t, c.code, res.code, c.name)
		assert.Equal(t, c.body, res.body, c.name)
	}
	code, _ := get(t, url)
	assert.Equal(t, http.StatusMethodNotAllowed, code)
}
