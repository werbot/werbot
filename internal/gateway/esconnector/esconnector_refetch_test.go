package esconnector

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/gateway"
)

// refetchTo is a RefreshCredential that counts its calls and returns value.
func refetchTo(value string, calls *atomic.Int32) func(context.Context) (gateway.Secret, error) {
	return func(context.Context) (gateway.Secret, error) {
		calls.Add(1)
		return passwordSecret(value), nil
	}
}

func basic(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// startAuthES is a fake database that answers 401 unless the request
// carries the Basic login of app with pass.
func startAuthES(t *testing.T, pass string) *fakeES {
	return startES(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != basic("app", pass) {
			esJSON(w, http.StatusUnauthorized, `{"error":{"type":"security_exception"},"status":401}`)
			return
		}
		esJSON(w, http.StatusOK, `{"ok":true}`)
	})
}

// TestESRefetchOn401: a 401 to the session's login reads the credential
// again once and sends the same request once more with the new value,
// which later requests keep; the same value or a failed reread passes the
// 401 to the client without a second request. The fake always runs; the
// stand (WERBOT_TEST_ES) too when it is set.
func TestESRefetchOn401(t *testing.T) {
	t.Run("fake", refetchFake)
	t.Run("stand", refetchStand)
}

func refetchFake(t *testing.T) {
	f := startAuthES(t, marker)
	old := passwordSecret("old-" + marker)
	var calls atomic.Int32
	g := serveGW(t, f, gwOpts{secret: &old, hooks: gateway.SessionHooks{RefreshCredential: refetchTo(marker, &calls)}})
	body := `{"query":{"match_all":{}}}`
	require.Equal(t, http.StatusOK, g.do(t, "POST", "/logs/_search", body).Status, "the refetched password")
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/", "").Status, "a later request keeps the new value")
	reqs := f.requests()
	require.Len(t, reqs, 3)
	assert.Equal(t, basic("app", string(old.Value)), reqs[0].Header.Get("Authorization"))
	for _, r := range reqs[1:] {
		assert.Equal(t, basic("app", marker), r.Header.Get("Authorization"))
	}
	assert.Equal(t, body, string(reqs[1].Body), "the same request, body included")
	assert.Equal(t, "/logs/_search", reqs[1].URI)
	assert.Equal(t, int32(1), calls.Load())

	for name, refresh := range map[string]func(context.Context) (gateway.Secret, error){
		"same value": refetchTo(string(old.Value), &calls),
		"reread failed": func(context.Context) (gateway.Secret, error) {
			calls.Add(1)
			return gateway.Secret{}, errors.New("credential store unavailable")
		},
	} {
		calls.Store(0)
		f := startAuthES(t, marker)
		g := serveGW(t, f, gwOpts{secret: &old, hooks: gateway.SessionHooks{RefreshCredential: refresh}})
		r := g.do(t, "GET", "/", "")
		assert.Equal(t, http.StatusUnauthorized, r.Status, name)
		assert.Contains(t, r.Body, "security_exception", name)
		assert.Len(t, f.requests(), 1, name)
		assert.Equal(t, int32(1), calls.Load(), name)
	}
}

// refetchStand: a refetched password logs in to the stand, the same value
// gets its 401.
func refetchStand(t *testing.T) {
	base := esStand(t)
	standAccounts(t, base)
	app := func(c *elasticsearchv1.Config) { c.Username = standApp }
	get := func(addr string) int {
		res, err := http.Get("http://" + addr + "/") //nolint:noctx // a test request to the loopback gateway
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		return res.StatusCode
	}
	var calls atomic.Int32
	old := passwordSecret("old-" + standPassword)
	assert.Equal(t, http.StatusOK, get(listenGW(t, base, app, old, gateway.SessionHooks{RefreshCredential: refetchTo(standPassword, &calls)})))
	assert.Equal(t, http.StatusUnauthorized, get(listenGW(t, base, app, old, gateway.SessionHooks{RefreshCredential: refetchTo(string(old.Value), &calls)})))
	assert.Equal(t, int32(2), calls.Load())
}

// TestDBConnectorsMapTargetAuth (elasticsearch): only a 401 to the
// session's login is the target's auth refusal; another status or a
// network error reads nothing again.
func TestDBConnectorsMapTargetAuth(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden, http.StatusInternalServerError} {
		f := startES(t, func(w http.ResponseWriter, _ *http.Request) { esJSON(w, status, `{}`) })
		var calls atomic.Int32
		g := serveGW(t, f, gwOpts{hooks: gateway.SessionHooks{RefreshCredential: refetchTo("new", &calls)}})
		assert.Equal(t, status, g.do(t, "GET", "/", "").Status)
		assert.Zero(t, calls.Load(), "status %d", status)
		assert.Len(t, f.requests(), 1)
	}

	f := startES(t, nil)
	f.Close() // the database is gone: a network error
	var calls atomic.Int32
	g := serveGW(t, f, gwOpts{hooks: gateway.SessionHooks{RefreshCredential: refetchTo("new", &calls)}})
	assert.Equal(t, http.StatusBadGateway, g.do(t, "GET", "/", "").Status)
	assert.Zero(t, calls.Load(), "a network error")

	// an approved agent write refused with its own write credential is not the session's login
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) { esJSON(w, http.StatusUnauthorized, `{}`) })
	h := agentHooks(1 << 20)
	h.PDP, h.Approver = approveWrites(), &fakeApprover{status: "approved"}
	h.WriteCredential = func(context.Context, string, [32]byte) (gateway.Secret, error) {
		return passwordSecret("write-pw"), nil
	}
	h.RefreshCredential = refetchTo("new", &calls)
	g = serveGW(t, es, gwOpts{hooks: h, cfg: agentUser})
	assert.Equal(t, http.StatusUnauthorized, g.do(t, "PUT", "/logs/_doc/1", `{"a":1}`).Status)
	assert.Zero(t, calls.Load(), "a refused write credential")
	assert.Len(t, es.requests(), 1)

	auth := startAuthES(t, "new")
	g = serveGW(t, auth, gwOpts{hooks: gateway.SessionHooks{RefreshCredential: refetchTo("new", &calls)}})
	assert.Equal(t, http.StatusOK, g.do(t, "GET", "/", "").Status, "a 401 to the session's login: refetched")
	assert.Equal(t, int32(1), calls.Load())
}
