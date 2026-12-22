package session

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// tokenEnv is an appEnv with a resource "prod" of a token type, and AppService
// for the caller p, whose access is the answer err.
type tokenEnv struct {
	appEnv
	prod   uuid.UUID
	p      principal.Principal
	err    error
	asked  []uuid.UUID // user and resource of the last access check
	client werbotv1connect.AppServiceClient
}

func newTokenEnv(t *testing.T) *tokenEnv {
	t.Helper()
	e := &tokenEnv{appEnv: newAppEnv(t)}
	e.prod, e.p = e.tokenResource(t, "prod", TokenTypes[0]), e.browser()
	access := func(_ context.Context, p principal.Principal, id uuid.UUID, _ netip.Addr) error {
		e.asked = []uuid.UUID{p.UserID, id}
		return e.err
	}
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewAppServiceHandler(struct {
		*AppHandler
		*AppTokenHandler
	}{NewAppHandler(e.svc, &fakeAccess{}, nil), NewAppTokenHandler(e.svc, access)}, connect.WithInterceptors(validate.NewInterceptor())))
	srv := httptest.NewServer(clientip.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.p.UserID != uuid.Nil {
			r = r.WithContext(principal.With(r.Context(), e.p))
		}
		mux.ServeHTTP(w, r)
	})))
	t.Cleanup(srv.Close)
	e.client = werbotv1connect.NewAppServiceClient(srv.Client(), srv.URL)
	return e
}

// tokenResource inserts a resource of a type in pool GatewayID.
func (e appEnv) tokenResource(t *testing.T, name, typ string) uuid.UUID {
	t.Helper()
	return e.scalarID(t, `INSERT INTO resource (org_id, name, type, category, gateway_id, config)
		VALUES ($1, $2, $3, 'containers', $4, '{}') RETURNING id`, e.f.OrgID, name, typ, e.f.GatewayID)
}

// cli is MemberID with a token of a new CLI session.
func (e *tokenEnv) cli(t *testing.T) principal.Principal {
	t.Helper()
	p := e.f.Principal(e.f.MemberID)
	p.AuthMethod, p.CLISessionID = principal.AuthMethodOAuth, e.cliSession(t, e.f.MemberID)
	return p
}

func (e *tokenEnv) open(t *testing.T, id uuid.UUID) (*werbotv1.OpenAppTokenResponse, error) {
	t.Helper()
	res, err := e.client.OpenAppToken(t.Context(), connect.NewRequest(&werbotv1.OpenAppTokenRequest{ResourceId: id.String()}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// opens returns the token of a call that succeeds.
func (e *tokenEnv) opens(t *testing.T, why string) *werbotv1.OpenAppTokenResponse {
	t.Helper()
	m, err := e.open(t, e.prod)
	require.NoError(t, err, why)
	return m
}

// issued counts the app sessions and app.open events.
func (e *tokenEnv) issued(t *testing.T) int {
	t.Helper()
	return e.count(t, "SELECT (SELECT count(*) FROM app_session) + (SELECT count(*) FROM audit_event WHERE action = 'app.open')")
}

// refused checks the code and exact text of a refusal that issues nothing.
func (e *tokenEnv) refused(t *testing.T, id uuid.UUID, code connect.Code, text, why string) {
	t.Helper()
	before := e.issued(t)
	_, err := e.open(t, id)
	ce, ok := errors.AsType[*connect.Error](err)
	require.True(t, ok, why)
	assert.Equal(t, code, ce.Code(), why)
	assert.Equal(t, text, ce.Message(), why)
	assert.Equal(t, before, e.issued(t), "%s: nothing is issued", why)
}

// A token is a live app session of the caller's browser or CLI session for the
// resource alone, stored as its hash and audited without its value.
func TestOpenAppToken(t *testing.T) {
	logs := captureLogs(t)
	e := newTokenEnv(t)
	cli := e.cli(t)
	for name, tc := range map[string]struct {
		p            principal.Principal
		browser, cli *uuid.UUID
	}{
		"browser session": {p: e.browser(), browser: &e.userSession},
		"CLI session":     {p: cli, cli: &cli.CLISessionID},
	} {
		e.p = tc.p
		m := e.opens(t, name)
		assert.Len(t, m.GetToken(), 43, name)
		assert.WithinDuration(t, time.Now().Add(AppTokenTTL), m.GetExpiresAt().AsTime(), 10*time.Second, name)
		assert.Equal(t, "https://prod.apps.example.test", m.GetUrl(), name)
		assert.Equal(t, []uuid.UUID{e.f.MemberID, e.prod}, e.asked, "%s: the access of the caller is checked", name)

		got, err := e.svc.CheckAppSession(t.Context(), e.f.OrgID, e.f.GatewayID, tokenHash(m.GetToken()))
		require.NoError(t, err, name)
		assert.Equal(t, AppSession{ID: got.ID, OrgID: e.f.OrgID, UserID: e.f.MemberID, ResourceID: e.prod, GatewayID: e.f.GatewayID,
			UserSessionID: tc.browser, CLISessionID: tc.cli, ExpiresAt: got.ExpiresAt}, got, name)
		assert.True(t, got.ExpiresAt.Equal(m.GetExpiresAt().AsTime()), name)

		var data string
		require.NoError(t, e.pool.QueryRow(t.Context(), `SELECT data::text FROM audit_event
			WHERE action = 'app.open' AND actor_user_id = $1 ORDER BY id DESC LIMIT 1`, e.f.MemberID).Scan(&data))
		assert.JSONEq(t, `{"resource_id": "`+e.prod.String()+`", "mode": "token"}`, data, name)
		assert.Zero(t, e.count(t, `SELECT (SELECT count(*) FROM app_session s WHERE strpos(row_to_json(s)::text, $1) > 0)
			+ (SELECT count(*) FROM audit_event a WHERE strpos(row_to_json(a)::text, $1) > 0)`, m.GetToken()), "%s: the token is stored in the clear", name)
		assert.False(t, strings.Contains(logs.String(), m.GetToken()), "%s: the token is in the log", name)
	}
}

// A token ends with the resource's max_duration and with the session it came
// from when either is earlier than an hour.
func TestOpenAppTokenExpiry(t *testing.T) {
	e := newTokenEnv(t)
	ends := func(want time.Duration, why string) {
		t.Helper()
		assert.WithinDuration(t, time.Now().Add(want), e.opens(t, why).GetExpiresAt().AsTime(), 10*time.Second, why)
	}
	e.exec(t, "UPDATE resource SET max_duration = '2 hours' WHERE id = $1", e.prod)
	ends(AppTokenTTL, "a longer max_duration")
	e.exec(t, "UPDATE resource SET max_duration = '20 minutes' WHERE id = $1", e.prod)
	ends(20*time.Minute, "a shorter max_duration")
	e.exec(t, "UPDATE user_session SET expires_at = now() + interval '5 minutes'")
	ends(5*time.Minute, "the end of the browser session")
	e.p = e.cli(t)
	ends(20*time.Minute, "a CLI session")
	e.exec(t, "UPDATE cli_session SET absolute_expires_at = now() + interval '10 minutes'")
	ends(10*time.Minute, "the hard end of the CLI session")
	e.exec(t, "UPDATE cli_session SET expires_at = now() + interval '5 minutes'")
	ends(5*time.Minute, "the idle end of the CLI session")
}

// Each refusal follows a token of the same resource and issues nothing.
func TestOpenAppTokenRejects(t *testing.T) {
	e := newTokenEnv(t)
	e.opens(t, "positive control")

	e.err = apperr.ErrNotFound
	e.refused(t, e.prod, connect.CodeNotFound, "not found", "no access")
	e.err = connect.NewError(connect.CodePermissionDenied, errors.New("mfa required"))
	e.refused(t, e.prod, connect.CodePermissionDenied, "mfa required", "a fresh factor is missing")
	e.err = nil

	other := dbtest.Seed(t, e.pool)
	e.refused(t, other.ResourceID, connect.CodeNotFound, "resource not found: not found", "a resource of another organization")
	e.refused(t, uuid.New(), connect.CodeNotFound, "resource not found: not found", "an unknown resource")
	e.refused(t, e.f.ResourceID, connect.CodeInvalidArgument, "resource type ssh does not use app tokens: invalid argument", "ssh")
	e.refused(t, e.site, connect.CodeInvalidArgument, "resource type site does not use app tokens: invalid argument", "an application of a browser")

	const ended = "the session of the caller has ended: unauthenticated"
	member, cli := e.p, e.cli(t)
	e.p = cli
	e.opens(t, "positive control: a CLI session")
	e.p.AgentID, e.p.RunID = new(uuid.New()), new(uuid.New())
	e.refused(t, e.prod, connect.CodePermissionDenied, "agents get no app token: permission denied", "an agent")
	e.p = cli
	e.p.UserID = e.f.OtherMemberID
	e.refused(t, e.prod, connect.CodeUnauthenticated, ended, "the CLI session of another user")
	e.p = cli
	for _, end := range []string{"expires_at", "absolute_expires_at"} {
		e.opens(t, "positive control before "+end)
		e.exec(t, "UPDATE cli_session SET "+end+" = now()")
		e.refused(t, e.prod, connect.CodeUnauthenticated, ended, "a CLI session past its "+end)
		e.exec(t, "UPDATE cli_session SET "+end+" = now() + interval '1 day'")
	}
	e.opens(t, "positive control before the revocation")
	e.exec(t, "UPDATE cli_session SET revoked_at = now()")
	e.refused(t, e.prod, connect.CodeUnauthenticated, ended, "a revoked CLI session")
	e.p = member
	e.p.UserID = e.f.OtherMemberID
	e.refused(t, e.prod, connect.CodeUnauthenticated, ended, "the browser session of another user")
	e.p = member
	e.opens(t, "positive control: the browser session is live")
	e.exec(t, "UPDATE user_session SET expires_at = now()")
	e.refused(t, e.prod, connect.CodeUnauthenticated, ended, "an ended browser session")
	e.p = principal.Principal{}
	e.refused(t, e.prod, connect.CodeUnauthenticated, "unauthenticated", "no caller")
	e.p = member

	e.exec(t, "UPDATE gateway SET apps_domain = '' WHERE id = $1", e.f.GatewayID)
	e.refused(t, e.prod, connect.CodeFailedPrecondition, "apps domain is not configured: failed precondition", "a pool without an apps domain")
}

// An issue clears the app sessions that ended long ago: a client asks for a new
// token every hour.
func TestOpenAppTokenClearsStale(t *testing.T) {
	e := newTokenEnv(t)
	e.opens(t, "the old token")
	e.exec(t, "UPDATE app_session SET expires_at = now() - interval '8 days'")
	e.opens(t, "the new token")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM app_session"))
}

// A resource whose clients send a token has no sign-in with a browser: neither
// its login page nor a login code.
func TestOpenAppRefusesTokenTypes(t *testing.T) {
	e := newAppEnv(t)
	e.openCode(t) // positive control: a site
	for _, typ := range TokenTypes {
		id := e.tokenResource(t, "r-"+typ, typ)
		for _, state := range []string{"", testState} {
			_, err := e.svc.OpenApp(t.Context(), e.browser(), OpenAppInput{ResourceID: id, State: state})
			require.ErrorIs(t, err, apperr.ErrInvalidArgument, typ)
			assert.EqualError(t, err, "open "+typ+" with werbot kube login: invalid argument")
		}
	}
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM app_login_code"), "only the positive control")
}
