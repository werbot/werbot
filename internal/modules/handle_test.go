package modules

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const (
	getProc = "/werbot.ee.v1.TestService/Get"
	setProc = "/werbot.ee.v1.TestService/Set"
)

// calls counts the requests that reached the module handlers.
type calls struct{ n int }

func (c *calls) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { c.n++; w.WriteHeader(http.StatusOK) })
}

// samlModule is module "a" gated by saml with a Connect service and HTTP routes.
func samlModule(c *calls) sdk.Module {
	return sdk.Module{Name: "a", Features: []sdk.Feature{sdk.FeatureSAML}, Init: func(_ context.Context, h sdk.Host) error {
		h.Handle("/werbot.ee.v1.TestService/", c.handler())
		h.Handle("/api/ee/a/", c.handler())
		return nil
	}}
}

func assertConnectError(t *testing.T, rec interface {
	Result() *http.Response
}, status int, code, msg string) {
	t.Helper()
	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	assert.Equal(t, status, res.StatusCode)
	assert.JSONEq(t, `{"code":"`+code+`","message":"`+msg+`"}`, body(t, res.Body))
}

func TestHandleNamespace(t *testing.T) {
	var h sdk.Host
	newTestHost(t, Config{}, grants{}, sdk.Module{Name: "a", Init: func(_ context.Context, host sdk.Host) error {
		h = host
		for _, p := range []string{"/werbot.v1.X/", "/api/ee/other/", "/api/ee/a", "/api/eex/a/", "GET /api/ee/a/x", "/x/a"} {
			assert.PanicsWithValue(t, `sdk: pattern "`+p+`" outside module namespace`, func() { host.Handle(p, http.NotFoundHandler()) }, p)
		}
		host.Handle("/api/ee/a/x", http.NotFoundHandler()) // positive control
		return nil
	}})
	assert.PanicsWithValue(t, "sdk: Handle called outside Init", func() { h.Handle("/api/ee/a/y", http.NotFoundHandler()) })
}

func TestHandleUnlicensed(t *testing.T) {
	var c calls
	mux := newTestHost(t, Config{}, grants{}, samlModule(&c))

	assertConnectError(t, serve(t.Context(), mux, http.MethodPost, getProc, "application/json"), http.StatusForbidden, "permission_denied", "feature not licensed")
	rec := serve(t.Context(), mux, http.MethodPost, getProc, "application/grpc")
	assert.Equal(t, "7", rec.Header().Get("Grpc-Status"), "gRPC PermissionDenied")
	rec = serve(t.Context(), mux, http.MethodGet, "/api/ee/a/x", "")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
	assert.Equal(t, "feature not licensed\n", rec.Body.String())
	assert.Zero(t, c.n, "handler not called")

	oss := newTestHost(t, Config{}, grants{}, sdk.Module{Name: "oss", Init: func(_ context.Context, h sdk.Host) error {
		h.Handle("/api/ee/oss/", c.handler())
		return nil
	}})
	assert.Equal(t, http.StatusOK, serve(t.Context(), oss, http.MethodGet, "/api/ee/oss/x", "").Code)
	assert.Equal(t, 1, c.n, "a module without features is always granted")
}

func TestHandleExpiredFreeze(t *testing.T) {
	var c calls
	cfg := Config{Mutating: map[string]bool{setProc: true}}
	mux := newTestHost(t, cfg, grants{sdk.FeatureSAML: {Enforce: true, Configure: true}}, samlModule(&c))
	assert.Equal(t, http.StatusOK, serve(t.Context(), mux, http.MethodPost, setProc, "application/json").Code, "positive control: valid")
	assert.Equal(t, 1, c.n)

	mux = newTestHost(t, cfg, grants{sdk.FeatureSAML: {Enforce: true}}, samlModule(&c))
	assertConnectError(t, serve(t.Context(), mux, http.MethodPost, setProc, "application/json"), http.StatusBadRequest, "failed_precondition", "license expired")
	assert.Equal(t, 1, c.n, "frozen: handler not called")
	assert.Equal(t, http.StatusOK, serve(t.Context(), mux, http.MethodPost, getProc, "application/json").Code, "reads keep working")
	assert.Equal(t, http.StatusOK, serve(t.Context(), mux, http.MethodPost, "/api/ee/a/hook", "application/json").Code, "module HTTP is not frozen")
	assert.Equal(t, 3, c.n)
}

func TestHandleAgentToken(t *testing.T) {
	var c calls
	mux := newTestHost(t, Config{}, grants{sdk.FeatureSAML: {Enforce: true, Configure: true}}, samlModule(&c))
	user := principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), Role: principal.RoleOwner}
	assert.Equal(t, http.StatusOK, serve(principal.With(t.Context(), user), mux, http.MethodPost, getProc, "application/json").Code, "positive control: a user")
	agent := uuid.New()
	for name, p := range map[string]principal.Principal{
		"agent id": {UserID: user.UserID, OrgID: user.OrgID, Role: user.Role, AgentID: &agent},
		"run id":   {UserID: user.UserID, OrgID: user.OrgID, Role: user.Role, RunID: &agent},
	} {
		assertConnectError(t, serve(principal.With(t.Context(), p), mux, http.MethodPost, getProc, "application/json"),
			http.StatusForbidden, "permission_denied", "not allowed for agent tokens")
		assert.Equal(t, 1, c.n, name)
	}
	both := principal.Principal{UserID: user.UserID, OrgID: user.OrgID, Role: user.Role, AgentID: &agent, RunID: &agent}
	assert.Equal(t, http.StatusOK, serve(principal.With(t.Context(), both), mux, http.MethodGet, "/api/ee/a/x", "").Code,
		"/api/ee/ is left to the edge and the module")
}

func TestHandleEnrollmentRequired(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	org := dbtest.Org(t, pool)
	admin := dbtest.User(t, pool, org, principal.RoleAdmin)
	var c calls
	mux := newTestHost(t, Config{}, grants{sdk.FeatureSAML: {Enforce: true, Configure: true}}, samlModule(&c))

	assert.Equal(t, http.StatusOK, serve(sessionCtx(t, pool, org, admin, -1), mux, http.MethodPost, getProc, "application/json").Code,
		"positive control: require_mfa off")
	_, err := sys.Exec(t.Context(), "UPDATE org_setting SET require_mfa = 'admins' WHERE org_id = $1", org)
	require.NoError(t, err)
	assertConnectError(t, serve(sessionCtx(t, pool, org, admin, -1), mux, http.MethodPost, getProc, "application/json"),
		http.StatusForbidden, "permission_denied", "mfa enrollment required")
	assert.Equal(t, 1, c.n, "handler not called")
}
