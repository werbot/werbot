package supportaccess

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	refused     = "not allowed for support access"
	readModule  = "/werbot.ee.v1.ChainService/ListChains"
	unreachable = "postgres://nobody@127.0.0.1:1/none?connect_timeout=1"
)

// gateRig is a gate in front of a mux that counts what reaches it and by whom. Its
// database cannot be reached.
type gateRig struct {
	handler http.Handler
	served  []principal.Principal
}

func newGateRig(t *testing.T) *gateRig {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), unreachable)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	r, mux := &gateRig{}, http.NewServeMux()
	for _, pattern := range []string{"/", "/werbot.v1.ResourceService/", "/werbot.v1.SessionService/", "/werbot.v1.AuditSinkService/", "/werbot.ee.v1.ChainService/",
		"/api/new", "GET /api/terminal", "GET /api/exports/{id}", "GET /api/recordings/{file}", "GET /api/sessions/{id}/live", "GET /api/sessions/{id}/moderate",
		"/api/ee/reports/", "/api/ee/sso/saml/"} {
		mux.HandleFunc(pattern, func(_ http.ResponseWriter, req *http.Request) {
			p, _ := principal.From(req.Context())
			r.served = append(r.served, p)
		})
	}
	sees := func(context.Context, principal.Principal, string) (uuid.UUID, error) { return uuid.New(), nil }
	left := func(context.Context, principal.Principal) (time.Duration, error) { return time.Hour, nil }
	r.handler = Gate(mux, map[string]bool{readModule: true}, sees, left, pool, slog.New(slog.DiscardHandler))
	return r
}

// ask sends request ("<method> <path>", POST without a method) as p and returns the
// status, the text of the refusal and whether a handler was called.
func (r *gateRig) ask(t *testing.T, request string, p *principal.Principal) (status int, refusal string, served bool) {
	t.Helper()
	method, path, ok := strings.Cut(request, " ")
	if !ok {
		method, path = http.MethodPost, request
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	if p != nil {
		req = req.WithContext(principal.With(req.Context(), *p))
	}
	before, res := len(r.served), httptest.NewRecorder()
	r.handler.ServeHTTP(res, req)
	refusal = strings.TrimSpace(res.Body.String())
	if refusal != "" && strings.HasPrefix(path, connectPrefix) {
		var body struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body), refusal)
		assert.Equal(t, "permission_denied", cmp.Or(body.Code, "none"))
		refusal = body.Message
	}
	return res.Code, refusal, len(r.served) > before
}

func people() (staff, admin principal.Principal) {
	admin = principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), Role: principal.RoleAdmin, SessionID: uuid.New()}
	staff = admin
	staff.UserID, staff.SupportRequestID = uuid.New(), new(uuid.New())
	return staff, admin
}

// TestSupportGateFailsClosed: a method and a path that nobody decided about are refused
// to support, with the one text for all, and served to the same role of the customer
// and to somebody who is not signed in. It does not matter how the person came in.
func TestSupportGateFailsClosed(t *testing.T) {
	r := newGateRig(t)
	staff, admin := people()
	cli := staff
	cli.SessionID, cli.CLISessionID = uuid.Nil, uuid.New()
	for _, c := range []struct {
		request string
		open    bool
	}{
		{"/werbot.v1.ResourceService/ListResources", true},
		{"/werbot.v1.ResourceService/NewMethod", false},
		{"/werbot.v1.ResourceService/UpdateResource", false},
		{"/werbot.v1.ResourceService/Update%52esource", false},
		{"GET /werbot.v1.ResourceService/UpdateResource", false},
		{"/werbot.v1.ResourceService/ListResources/", false},
		{readModule, true},
		{"/werbot.ee.v1.ChainService/SetChain", false},
		{"/werbot.ee.v1.ChainService/NewMethod", false},
		{"GET /", true},
		{"GET /settings/support-access", true},
		{"GET /api/new", false},
		{"GET /api/terminal", true},
		{"HEAD /api/terminal", true},
		{"GET /api/exports/1", false},
		{"HEAD /api/exports/1", false},
		{"GET /api/sessions/1/moderate", false},
		{"GET /api/ee/sso/saml/1/metadata", true},
		{"GET /api/ee/reports/runs/1", false},
	} {
		_, _, served := r.ask(t, c.request, &admin)
		require.True(t, served, "control: %s", c.request)
		_, _, served = r.ask(t, c.request, nil)
		require.True(t, served, "not signed in: %s", c.request)
		for _, p := range []principal.Principal{staff, cli} {
			status, refusal, served := r.ask(t, c.request, &p)
			assert.Equal(t, c.open, served, c.request)
			if !c.open {
				assert.Equal(t, http.StatusForbidden, status, c.request)
				if !strings.HasPrefix(c.request, "HEAD") {
					assert.Equal(t, refused, refusal, c.request)
				}
			}
		}
	}
}

// TestSupportAgentRefused: a token of an agent of support reaches nothing, not even
// what the person may read.
func TestSupportAgentRefused(t *testing.T) {
	r := newGateRig(t)
	staff, admin := people()
	const list = "/werbot.v1.ResourceService/ListResources"
	agent, regular := staff, admin
	agent.AgentID, agent.RunID = new(uuid.New()), new(uuid.New())
	regular.AgentID, regular.RunID = agent.AgentID, agent.RunID
	for _, p := range []principal.Principal{staff, regular} {
		_, _, served := r.ask(t, list, &p)
		require.True(t, served, "control")
	}
	_, refusal, served := r.ask(t, list, &agent)
	assert.Equal(t, refused, refusal)
	assert.False(t, served)
}

// TestSupportOwnRole: what is only for the person's own objects is served with the role
// member and the mark of support; everything else keeps the role.
func TestSupportOwnRole(t *testing.T) {
	r := newGateRig(t)
	staff, admin := people()
	member := staff
	member.Role = principal.RoleMember
	for request, want := range map[string]principal.Principal{
		"/werbot.v1.SessionService/TerminateSession": member,
		"GET /api/terminal":                          member,
		"/werbot.v1.SessionService/ListSessions":     staff,
	} {
		_, _, served := r.ask(t, request, &staff)
		require.True(t, served, request)
		assert.Equal(t, want, r.served[len(r.served)-1], request)
		r.ask(t, request, &admin)
		assert.Equal(t, admin, r.served[len(r.served)-1], "control: %s", request)
	}
}

// TestSupportGateWithoutDatabase: what needs an event is refused when the database
// does not answer, and the reason is not told. A regular member needs no database.
func TestSupportGateWithoutDatabase(t *testing.T) {
	r := newGateRig(t)
	staff, admin := people()
	id := uuid.NewString()
	for _, request := range []string{"GET /api/recordings/" + id + ".cast", "GET /api/sessions/" + id + "/live"} {
		_, _, served := r.ask(t, request, &admin)
		require.True(t, served, "control: %s", request)
		status, refusal, served := r.ask(t, request, &staff)
		assert.False(t, served, request)
		assert.Equal(t, http.StatusServiceUnavailable, status, request)
		assert.Equal(t, "unavailable", refusal, request)
	}
}
