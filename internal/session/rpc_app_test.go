package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
)

// fakeAccess allows the resources in allow and records what it was asked.
type fakeAccess struct {
	mu    sync.Mutex
	allow map[uuid.UUID]bool
	asked []uuid.UUID // org, user, resource of each call, flattened
}

func (f *fakeAccess) CheckConnect(_ context.Context, org, user, res uuid.UUID, _ netip.Addr) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, org, user, res)
	if !f.allow[res] {
		return apperr.ErrNotFound
	}
	return nil
}

// appClient serves AppService with the principal named by the X-User header.
func appClient(t *testing.T, e appEnv, acc AccessChecker, users map[string]principal.Principal) werbotv1connect.AppServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewAppServiceHandler(NewAppHandler(e.svc, acc, samlProvider(t, e.svc)), connect.WithInterceptors(validate.NewInterceptor())))
	srv := httptest.NewServer(clientip.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := users[r.Header.Get("X-User")]; ok {
			r = r.WithContext(principal.With(r.Context(), p))
		}
		mux.ServeHTTP(w, r)
	})))
	t.Cleanup(srv.Close)
	return werbotv1connect.NewAppServiceClient(srv.Client(), srv.URL)
}

func openReq(user string, m *werbotv1.OpenAppRequest) *connect.Request[werbotv1.OpenAppRequest] {
	r := connect.NewRequest(m)
	r.Header().Set("X-User", user)
	return r
}

func TestOpenAppDenied(t *testing.T) {
	logs := captureLogs(t)
	e := newAppEnv(t)
	acc := &fakeAccess{allow: map[uuid.UUID]bool{e.site: true, e.f.ResourceID: true}}
	cli := e.f.Principal(e.f.MemberID)
	cli.AuthMethod, cli.CLISessionID = principal.AuthMethodOAuth, e.cliSession(t, e.f.MemberID)
	c := appClient(t, e, acc, map[string]principal.Principal{"browser": e.browser(), "cli": cli})
	ctx := context.Background()
	open := func(user string, m *werbotv1.OpenAppRequest) (string, connect.Code) {
		res, err := c.OpenApp(ctx, openReq(user, m))
		if err != nil {
			return "", connect.CodeOf(err)
		}
		return res.Msg.GetUrl(), 0
	}
	id := e.site.String()

	url, code := open("browser", &werbotv1.OpenAppRequest{ResourceId: id, Next: "/d/x"})
	require.Zero(t, code, "positive control")
	assert.Equal(t, "https://grafana.apps.example.test/.werbot/login?next=%2Fd%2Fx", url)
	assert.Equal(t, []uuid.UUID{e.f.OrgID, e.f.MemberID, e.site}, acc.asked, "the policy is asked about the caller, from the principal")

	// access is decided by the policy: a denial is NotFound and issues no code
	acc.allow[e.site] = false
	_, code = open("browser", &werbotv1.OpenAppRequest{ResourceId: id, State: testState})
	assert.Equal(t, connect.CodeNotFound, code)
	assert.Zero(t, e.count(t, "SELECT count(*) FROM app_login_code"))
	acc.allow[e.site] = true

	_, code = open("browser", &werbotv1.OpenAppRequest{ResourceId: e.f.ResourceID.String()})
	assert.Equal(t, connect.CodeInvalidArgument, code, "a resource that is not an application")
	_, code = open("browser", &werbotv1.OpenAppRequest{ResourceId: id, State: "short"})
	assert.Equal(t, connect.CodeInvalidArgument, code)
	_, code = open("browser", &werbotv1.OpenAppRequest{ResourceId: "not-a-uuid"})
	assert.Equal(t, connect.CodeInvalidArgument, code)
	_, code = open("none", &werbotv1.OpenAppRequest{ResourceId: id})
	assert.Equal(t, connect.CodeUnauthenticated, code, "no principal")

	url, code = open("browser", &werbotv1.OpenAppRequest{ResourceId: id, State: testState})
	require.Zero(t, code)
	assert.Contains(t, url, "/.werbot/callback?code=", "positive control before the CLI refusal")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM app_login_code"))
	_, code = open("cli", &werbotv1.OpenAppRequest{ResourceId: id, State: testState})
	assert.Equal(t, connect.CodePermissionDenied, code, "a code needs a browser session")
	url, code = open("cli", &werbotv1.OpenAppRequest{ResourceId: id})
	require.Zero(t, code)
	assert.Contains(t, url, "/.werbot/login", "without a state a CLI session gets the login URL")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM app_login_code"), "no code for the CLI")

	e.exec(t, "UPDATE gateway SET apps_domain = '' WHERE id = $1", e.f.GatewayID)
	_, code = open("browser", &werbotv1.OpenAppRequest{ResourceId: id})
	assert.Equal(t, connect.CodeFailedPrecondition, code, "a pool without an apps domain")
	assert.NotContains(t, logs.String(), "code=", "no login URL or code in the log")
	assert.NotContains(t, logs.String(), testState)
}
