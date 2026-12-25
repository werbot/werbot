package app

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

// The server serves the SAML addresses to anybody, before the UI: a service
// provider posts its request from its own site and the browser goes to the UI.
func TestServeSAMLRoutes(t *testing.T) {
	const sp, acs = "https://sp.example.test/metadata", "https://sp.example.test/acs"
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	var id uuid.UUID
	require.NoError(t, dbtest.SystemPool(t, pool).QueryRow(t.Context(), `INSERT INTO resource (org_id, name, type, category, config)
		VALUES ($1, 'gcp', 'gcp_console', 'clouds', jsonb_build_object('spEntityId', $2::text, 'acsUrl', $3::text)) RETURNING id`,
		f.OrgID, sp, acs).Scan(&id))
	cfg := config.Config{HTTPAddr: freeAddr(t), WebURL: "https://ui.example.test", WebEmbedded: true}
	startServe(t, cfg, pool, nil, fstest.MapFS{"index.html": {Data: []byte("the UI")}}, slog.New(slog.DiscardHandler))
	base := "http://" + cfg.HTTPAddr + "/saml/" + f.OrgID.String()

	code, body := get(t, base+"/metadata")
	assert.Equal(t, http.StatusNotFound, code, "no key yet")
	assert.NotContains(t, body, "the UI")

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	doc := samltest.AuthnRequest("_r1", sp, acs)
	post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/sso", strings.NewReader(samltest.PostParams(doc, "state").Encode()))
	require.NoError(t, err)
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	redirect, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/sso?"+samltest.RedirectParams(doc, "state").Encode(), nil)
	require.NoError(t, err)
	want := "https://ui.example.test/apps/" + id.String() + "/console?" + url.Values{"in_response_to": {"_r1"}, "relay_state": {"state"}}.Encode()
	for _, req := range []*http.Request{post, redirect} {
		req.Header.Set("Origin", "https://sp.example.test")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		res, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		assert.Equal(t, http.StatusSeeOther, res.StatusCode, req.Method)
		assert.Equal(t, want, res.Header.Get("Location"), req.Method)
	}
}
