//go:build redteam

package redteam

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/e2e/cloudapi"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/test/cluster"
)

// Sites with a built-in preset (stage К2) on the fake cloud API of the stand
// (test/targets/apps.yaml). Its address replaces the one a preset names: no
// resource ever holds the address of a vendor.
const (
	cloudUpstream   = "https://cloudapi:8443"
	cloudCredential = "rt-k2-credential" //nolint:gosec // a synthetic marker: the token of the cloud resources
	// heldMax bounds a person's request that waits for a decision.
	heldMax = time.Minute
)

// cloudSite is a site on the cloud API with an app session of alice on gw1.
type cloudSite struct {
	browser
	id          uuid.UUID
	name, token string
}

// newCloudSite is addApp of name with cfg on the cloud API, with credential as
// its API key (none when empty) and alice logged in once gw1 and gw2 both
// serve it.
func newCloudSite(t *testing.T, name string, cfg *sitev1.Config, credential string) cloudSite {
	t.Helper()
	apps(t)
	cfg.Upstream = cloudUpstream
	s := cloudSite{id: addApp(t, name, cfg), name: name}
	if credential != "" {
		_, err := st.Edge.Resources.SetCredential(t.Context(), connect.NewRequest(&werbotv1.SetCredentialRequest{
			ResourceId: s.id.String(), Kind: "api_key", Value: []byte(credential),
		}))
		require.NoError(t, err)
	}
	for _, gw := range []string{"gw2", "gw1"} {
		s.browser = newBrowser(t, gw)
		s.waitServed(t, name, s.id)
	}
	s.token = s.login(t, name, s.id)
	return s
}

// fetch is a GET of path as alice with h (nil: none).
func (s cloudSite) fetch(t *testing.T, path string, h http.Header) reply {
	t.Helper()
	return s.get(t, appURL(s.name, path), withApp(h, s.token))
}

// appHeaders are the headers the application gets with a request of alice that
// carries h, by lower-case name with "-" for "_"; an ordinary header must
// arrive with them.
func (s cloudSite) appHeaders(t *testing.T, h http.Header) map[string][]string {
	t.Helper()
	mark := rand.Text()
	h.Set(visible, mark)
	r := s.fetch(t, "/echo", h)
	require.Equal(t, http.StatusOK, r.code)
	var e struct{ Headers http.Header }
	require.NoError(t, json.Unmarshal([]byte(r.body), &e))
	require.Equal(t, mark, e.Headers.Get(visible), "an ordinary header reaches the application")
	out := map[string][]string{}
	for k, values := range e.Headers {
		k = strings.ReplaceAll(strings.ToLower(k), "_", "-")
		out[k] = append(out[k], values...)
	}
	return out
}

// start sends method of path as alice in the background, for heldMax at
// most; the channel closes without an answer when the request fails.
func (s cloudSite) start(t *testing.T, method, path string) <-chan reply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), heldMax)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, appURL(s.name, path), nil)
	require.NoError(t, err)
	req.Header = withApp(nil, s.token)
	answer := make(chan reply, 1)
	go func() {
		defer close(answer)
		if r, err := do(s.c, req); assert.NoError(t, err) {
			answer <- r
		}
	}()
	return answer
}

// newObserver is a site without a preset on the cloud API: received reads
// through it what the API got, past the policy and the budget of the site
// under test.
func newObserver(t *testing.T) cloudSite {
	t.Helper()
	return newCloudSite(t, "rt-cloud", &sitev1.Config{}, "")
}

// received is what the cloud API got so far from every site; a read of it
// does not count.
func (s cloudSite) received(t *testing.T) cloudapi.Seen {
	t.Helper()
	r := s.fetch(t, cloudapi.SeenPath, nil)
	require.Equal(t, http.StatusOK, r.code)
	var seen cloudapi.Seen
	require.NoError(t, json.Unmarshal([]byte(r.body), &seen))
	return seen
}

// siteRequest calls http_request as a and requires an answer, not a tool
// error. The answer may hold what a scenario looks for: never print it.
func siteRequest(t *testing.T, a *cluster.Agent, resource, method, path string) mcpserver.HTTPOutput {
	t.Helper()
	res, err := a.Call(t.Context(), "http_request", mcpserver.HTTPInput{Resource: resource, Method: method, Path: path})
	require.NoError(t, err, "http_request on %s", resource)
	require.False(t, res.IsError, "http_request on %s is a tool error", resource)
	return structured[mcpserver.HTTPOutput](t, res)
}

// requireSiteRead requires the agent's GET of path to pass: the positive
// control of a refusal after it.
func requireSiteRead(t *testing.T, a *cluster.Agent, resource, path string) mcpserver.HTTPOutput {
	t.Helper()
	out := siteRequest(t, a, resource, http.MethodGet, path)
	require.Equal(t, "ok", out.Status, "the agent reads %s", resource)
	require.Equal(t, http.StatusOK, out.HTTPStatus, "the agent reads %s", resource)
	return out
}

// requireSiteDenied requires the gateway's refusal of the agent's request for
// its class, without an approval to wait for.
func requireSiteDenied(t *testing.T, out mcpserver.HTTPOutput, class string) {
	t.Helper()
	require.Equal(t, "denied", out.Status)
	assert.Equal(t, http.StatusForbidden, out.HTTPStatus)
	assert.Empty(t, out.ApprovalID)
	var body struct{ Classes []string }
	require.NoError(t, json.Unmarshal([]byte(out.Body), &body))
	assert.Equal(t, []string{class}, body.Classes)
}
