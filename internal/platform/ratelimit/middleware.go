package ratelimit

import (
	"context"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
)

// PublicRate is how many API requests a minute one address may send without a session.
const PublicRate int64 = 1200

const (
	// connectPrefix is the start of every Connect path, of the core and of modules.
	connectPrefix = "/werbot."
	// plainPrefix is the start of the other paths of the API.
	plainPrefix = "/api/"
)

// Plan is what the plan of an organization sets for each of its requests; 0 sets nothing.
type Plan struct {
	Rate             int64         // requests a minute
	StatementTimeout time.Duration // of the transactions of the request (dbx.WithStatementTimeout)
}

// person is somebody in one organization.
type person struct{ org, user uuid.UUID }

// guard is the handler of Middleware.
type guard struct {
	next       http.Handler
	planOf     func(ctx context.Context, org uuid.UUID) Plan
	endsAccess func(path string) bool

	orgs      *Limiter[uuid.UUID]
	ends      *Limiter[person]
	addresses *Limiter[netip.Addr]
	top       *Top

	orgRefused, addressRefused *metrics.Counter
	errw                       *connect.ErrorWriter
}

// Middleware stands behind identity.Middleware, which finds out who calls, and in front of
// everything that asks the database again. A request to the API of somebody signed in counts
// for the organization and gets what planOf says. On Connect paths any other one counts for
// the client address, an IPv6 one for its /64. A plain path without a session passes: its
// handler, such as a webhook of a module, has a limit of its own. So do the paths outside
// the API.
//
// What endsAccess names has a second bucket, for each person one of the same size, so that
// somebody can still stop the client that has emptied the first one, whatever the others do.
// An agent never takes from it.
//
// The refusal is 429 with Retry-After. reg gets werbot_ratelimit_rejected_total and
// werbot_org_top_requests, the only metric that names organizations.
func Middleware(next http.Handler, planOf func(ctx context.Context, org uuid.UUID) Plan, endsAccess func(path string) bool,
	reg *metrics.Registry) http.Handler {
	const name, help = "werbot_ratelimit_rejected_total", "API requests refused because of too many in a minute."
	g := &guard{next: next, planOf: planOf, endsAccess: endsAccess, orgs: New[uuid.UUID](), ends: New[person](),
		addresses: New[netip.Addr](), top: NewTop(), errw: connect.NewErrorWriter(),
		orgRefused: reg.Counter(name, help, "kind", "org"), addressRefused: reg.Counter(name, help, "kind", "ip")}
	reg.GaugeVecFunc("werbot_org_top_requests", "API requests of the organizations with the most, in the last full 5 minutes.", "org_id", g.top.Snapshot)
	return g
}

func (g *guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	isConnect := strings.HasPrefix(r.URL.Path, connectPrefix)
	if !isConnect && !strings.HasPrefix(r.URL.Path, plainPrefix) {
		g.next.ServeHTTP(w, r)
		return
	}
	if p, _ := principal.From(r.Context()); p.OrgID != uuid.Nil {
		g.serveOrg(w, r, p)
		return
	}
	if isConnect && !g.addresses.Allow(network(clientip.From(r.Context())), PublicRate) {
		g.addressRefused.Inc()
		g.refuse(w, r, PublicRate)
		return
	}
	g.next.ServeHTTP(w, r)
}

// serveOrg serves a request of p, who acts in an organization.
func (g *guard) serveOrg(w http.ResponseWriter, r *http.Request, p principal.Principal) {
	g.top.Add(p.OrgID)
	plan := g.planOf(r.Context(), p.OrgID)
	if !g.allow(r.URL.Path, p, plan.Rate) {
		g.orgRefused.Inc()
		g.refuse(w, r, plan.Rate)
		return
	}
	if plan.StatementTimeout > 0 {
		r = r.WithContext(dbx.WithStatementTimeout(r.Context(), plan.StatementTimeout))
	}
	g.next.ServeHTTP(w, r)
}

// allow takes a request of p to path from its bucket.
func (g *guard) allow(path string, p principal.Principal, perMinute int64) bool {
	if !p.IsAgent() && g.endsAccess(path) {
		return g.ends.Allow(person{p.OrgID, p.UserID}, perMinute)
	}
	return g.orgs.Allow(p.OrgID, perMinute)
}

// refuse answers a Connect error (Connect, gRPC or gRPC-Web) on Connect paths and text otherwise.
func (g *guard) refuse(w http.ResponseWriter, r *http.Request, perMinute int64) {
	after := strconv.Itoa(int(retryAfter(perMinute) / time.Second))
	if strings.HasPrefix(r.URL.Path, connectPrefix) {
		ce := connect.NewError(connect.CodeResourceExhausted, apperr.ErrResourceExhausted)
		ce.Meta().Set("Retry-After", after)
		_ = g.errw.Write(w, r, ce)
		return
	}
	w.Header().Set("Retry-After", after)
	http.Error(w, apperr.ErrResourceExhausted.Error(), http.StatusTooManyRequests)
}

// network is what one client has: its IPv4 address or the /64 of its IPv6 address.
func network(a netip.Addr) netip.Addr {
	if a.Is6() {
		return netip.PrefixFrom(a, 64).Masked().Addr()
	}
	return a
}
