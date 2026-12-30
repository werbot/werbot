package ratelimit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	listTeams = "/werbot.v1.TeamService/ListTeams"
	endRun    = "/werbot.v1.AgentService/EndRun"
	getPlan   = "/werbot.ee.v1.CloudService/GetPlan"
)

// rig is Middleware in front of a handler that counts. Plans of organizations are in plans.
type rig struct {
	reg    *metrics.Registry
	plans  map[uuid.UUID]Plan
	served int
	http.Handler
}

func newRig() *rig {
	r := &rig{reg: metrics.NewRegistry(), plans: map[uuid.UUID]Plan{}}
	r.Handler = Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { r.served++ }),
		func(_ context.Context, org uuid.UUID) Plan { return r.plans[org] }, func(path string) bool { return path == endRun }, r.reg)
	return r
}

// send sends n requests to path as p from ip and returns how many were served and the last answer.
func (r *rig) send(path string, p *principal.Principal, ip string, n int) (served int, last *httptest.ResponseRecorder) {
	h := clientip.Middleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if p != nil {
			req = req.WithContext(principal.With(req.Context(), *p))
		}
		r.ServeHTTP(w, req)
	}))
	before := r.served
	for range n {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = netip.AddrPortFrom(netip.MustParseAddr(ip), 1234).String()
		last = httptest.NewRecorder()
		h.ServeHTTP(last, req)
	}
	return r.served - before, last
}

func member(org uuid.UUID) *principal.Principal {
	return &principal.Principal{UserID: uuid.New(), OrgID: org, Role: principal.RoleMember}
}

func agent(org uuid.UUID) *principal.Principal {
	id, p := uuid.New(), member(org)
	p.AgentID, p.RunID = &id, &id
	return p
}

const ip = "203.0.113.7"

func (r *rig) metrics() string {
	w := httptest.NewRecorder()
	r.reg.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return w.Body.String()
}

// TestMiddlewareOrg: the people and agents of an organization have one bucket for all paths of
// the API, also from different addresses; another organization has its own.
func TestMiddlewareOrg(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, a, b := newRig(), uuid.New(), uuid.New()
		r.plans[a], r.plans[b] = Plan{Rate: 4}, Plan{Rate: 4}
		for i, path := range []string{listTeams, getPlan, "/api/exports/x"} {
			served, _ := r.send(path, member(a), "203.0.113."+string(rune('1'+i)), 1)
			assert.Equal(t, 1, served, path)
		}
		served, _ := r.send(listTeams, agent(a), ip, 1)
		assert.Equal(t, 1, served)

		served, res := r.send(getPlan, member(a), ip, 1)
		assert.Zero(t, served)
		assert.Equal(t, http.StatusTooManyRequests, res.Code)
		assert.Equal(t, "15", res.Header().Get("Retry-After"))
		assert.Equal(t, "application/json", res.Header().Get("Content-Type"))
		assert.JSONEq(t, `{"code":"resource_exhausted","message":"too many requests"}`, res.Body.String())
		served, res = r.send("/api/exports/x", member(a), ip, 1)
		assert.Zero(t, served)
		assert.Equal(t, http.StatusTooManyRequests, res.Code)
		assert.Equal(t, "15", res.Header().Get("Retry-After"))
		assert.Equal(t, "too many requests\n", res.Body.String())

		served, _ = r.send(listTeams, member(b), ip, 9)
		assert.Equal(t, 4, served, "B")
		time.Sleep(15 * time.Second)
		served, _ = r.send(listTeams, member(a), ip, 9)
		assert.Equal(t, 1, served, "after Retry-After")
	})
}

// TestMiddlewareEndsAccess: what ends an access works when the organization has no request
// left, for each person as often as the plan has requests. An agent cannot use it, nor use it up.
func TestMiddlewareEndsAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, a := newRig(), uuid.New()
		r.plans[a] = Plan{Rate: 3}
		served, _ := r.send(endRun, agent(a), ip, 9)
		assert.Equal(t, 3, served, "control: the requests of an agent are of the first bucket")
		served, _ = r.send(listTeams, member(a), ip, 1)
		assert.Zero(t, served, "which is empty")
		one, other := member(a), member(a)
		served, res := r.send(endRun, one, ip, 9)
		assert.Equal(t, 3, served)
		assert.Equal(t, http.StatusTooManyRequests, res.Code, "it has an end too")
		served, _ = r.send(endRun, other, ip, 9)
		assert.Equal(t, 3, served, "of each person")
		one.OrgID = uuid.New()
		r.plans[one.OrgID] = Plan{Rate: 2}
		served, _ = r.send(endRun, one, ip, 9)
		assert.Equal(t, 2, served, "in each organization")
	})
}

func TestMiddlewareNoLimit(t *testing.T) {
	r := newRig()
	served, _ := r.send(listTeams, member(uuid.New()), ip, 2000)
	assert.Equal(t, 2000, served)
}

// TestMiddlewareAddress: a caller without an organization counts by address, on Connect paths.
func TestMiddlewareAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const login = "/werbot.v1.AuthService/Login"
		r := newRig()
		served, res := r.send(login, nil, ip, 1201)
		assert.Equal(t, 1200, served)
		assert.Equal(t, http.StatusTooManyRequests, res.Code)
		assert.Equal(t, "1", res.Header().Get("Retry-After"))
		served, _ = r.send(login, &principal.Principal{UserID: uuid.New()}, ip, 1)
		assert.Zero(t, served, "a principal without an organization")
		served, _ = r.send(login, nil, "203.0.113.8", 1)
		assert.Equal(t, 1, served)
		served, _ = r.send(login, nil, "2001:db8:1:2::1", 1200)
		assert.Equal(t, 1200, served)
		served, _ = r.send(login, nil, "2001:db8:1:2:ffff::1", 1)
		assert.Zero(t, served, "the same /64")
		served, _ = r.send(login, nil, "2001:db8:1:3::1", 1)
		assert.Equal(t, 1, served, "another /64")
	})
}

// TestMiddlewarePaths: what is not of the API passes, and so do the plain paths of the API for
// a caller without a session.
func TestMiddlewarePaths(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, a := newRig(), uuid.New()
		r.plans[a] = Plan{Rate: 1}
		r.send(listTeams, member(a), ip, 2)
		r.send(listTeams, nil, ip, 1201)
		for _, path := range []string{"/healthz", "/readyz", "/v1/ssh/x", "/install.sh", "/oauth/token", "/saml/x", "/"} {
			for name, p := range map[string]*principal.Principal{"signed in": member(a), "not signed in": nil} {
				served, _ := r.send(path, p, ip, 3)
				assert.Equal(t, 3, served, "%s, %s", path, name)
			}
		}
		served, _ := r.send("/api/ee/scim/v2/Users", nil, ip, 3)
		assert.Equal(t, 3, served)
	})
}

// TestMiddlewareClients: each kind of client understands the refusal.
func TestMiddlewareClients(t *testing.T) {
	r, a := newRig(), uuid.New()
	r.plans[a] = Plan{Rate: 1}
	r.send(listTeams, member(a), ip, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.ServeHTTP(w, req.WithContext(principal.With(req.Context(), *member(a))))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	for name, option := range map[string]connect.ClientOption{"Connect": connect.WithClientOptions(), "gRPC": connect.WithGRPC(), "gRPC-Web": connect.WithGRPCWeb()} {
		_, err := connect.NewClient[emptypb.Empty, emptypb.Empty](srv.Client(), srv.URL+listTeams, option).
			CallUnary(t.Context(), connect.NewRequest(&emptypb.Empty{}))
		var ce *connect.Error
		require.ErrorAs(t, err, &ce, name)
		assert.Equal(t, connect.CodeResourceExhausted, ce.Code(), name)
		assert.Equal(t, "too many requests", ce.Message(), name)
		assert.Equal(t, "60", ce.Meta().Get("Retry-After"), name)
	}
}

func TestMiddlewareMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, a := newRig(), uuid.New()
		r.plans[a] = Plan{Rate: 1}
		for range 11 {
			r.send(listTeams, member(uuid.New()), ip, 5)
		}
		r.send(listTeams, member(a), ip, 3)
		r.send(listTeams, nil, ip, 1201)
		time.Sleep(topWindow)
		out := r.metrics()
		assert.Contains(t, out, `werbot_ratelimit_rejected_total{kind="org"} 2`+"\n")
		assert.Contains(t, out, `werbot_ratelimit_rejected_total{kind="ip"} 1`+"\n")
		assert.Len(t, regexp.MustCompile(`(?m)^werbot_org_top_requests\{org_id="[0-9a-f-]{36}"\} 5$`).FindAllString(out, -1), topN)
		assert.NotContains(t, out, a.String(), "the one with the fewest")
	})
}

// BenchmarkMiddlewareOrg is what the limit costs a request. The budget of 1 µs and no allocation
// is for the rate alone. A time for a statement takes three more allocations and may take longer:
// the context has to carry it to the database, and the request the context.
func BenchmarkMiddlewareOrg(b *testing.B) {
	for name, plan := range map[string]Plan{"rate": {Rate: 1 << 30}, "rate and statement": {Rate: 1 << 30, StatementTimeout: 10 * time.Second}} {
		b.Run(name, func(b *testing.B) {
			h := Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), func(context.Context, uuid.UUID) Plan { return plan },
				func(string) bool { return false }, metrics.NewRegistry())
			requests := make([]*http.Request, 5000)
			for i := range requests {
				req := httptest.NewRequest(http.MethodPost, listTeams, nil)
				requests[i] = req.WithContext(principal.With(req.Context(), *member(uuid.New())))
				h.ServeHTTP(nil, requests[i])
			}
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				h.ServeHTTP(nil, requests[i%len(requests)])
			}
		})
	}
}
