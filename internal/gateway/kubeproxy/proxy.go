package kubeproxy

import (
	"cmp"
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/connector/kubernetes"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
)

// Refusals of the handler.
const (
	errAmbiguousPath = "werbot: ambiguous request path"
	errUpgrade       = "werbot: upgrade is not supported for this path"
	errNodePath      = "werbot: this path of a node is not supported"
)

// strip are the client's headers that could be a second identity at the API
// server, name another method or path than the journal has, or are for the API
// server to set: the id of its audit event and the mark of a request that comes
// from another of its replicas. The client's Authorization never passes the proxy
// core.
var strip = []string{
	"Impersonate-*", "X-Remote-*", "Sec-WebSocket-*", "Audit-ID", "X-Kubernetes-Peer-Proxied",
	"X-HTTP-Method-Override", "X-HTTP-Method", "X-Method-Override", "X-Original-URL", "X-Rewrite-URL",
}

// Handler serves the requests of one session.
type Handler struct {
	session *gateway.Session
	cluster *Cluster
	core    *httpproxy.Proxy
	guard   *dbproxy.Guard // writes the querylog; core closes it
	t0      time.Time      // the zero of the lines' times
	acts    *dbproxy.Impersonation
	refused error           // why the session has no identity: every request is answered 403
	filter  *gateway.Filter // every answer passes it; nil: none
	streams atomic.Int32    // upgraded connections open now (takeStream)
}

// NewHandler is the handler of s for the cluster c of cfg, which it closes; the
// hooks of s are in ctx. A session of an agent is refused.
func NewHandler(ctx context.Context, s *gateway.Session, c *Cluster, cfg *kubernetesv1.Config) (*Handler, error) {
	if err := refuseAgent(s); err != nil {
		return nil, err
	}
	id, refused := NewIdentity(s, cfg)
	all := gateway.HooksFrom(ctx)
	hooks := gateway.SessionHooks{Redact: all.Redact, Filter: all.Filter}
	h := &Handler{session: s, cluster: c, refused: refused, filter: hooks.Filter, t0: time.Now(),
		acts:  &dbproxy.Impersonation{User: id.User, UID: id.UID, Groups: id.Groups},
		guard: dbproxy.NewGuard(s, hooks, dbproxy.GuardConfig{Type: kubernetes.TypeName, Metrics: s.Metrics})}
	core, err := httpproxy.New(s, httpproxy.Config{
		Upstream: c.host, Transport: c, SetHeaders: id.headers(), StripExtra: strip,
		Injection: httpproxy.Injection{Secret: s.Secret}, // not injected, only masked: the Cluster signs in
		Guard:     h.guard, Hooks: hooks, LogBodies: true, Annotate: h.annotate, Stream: streamMode,
		Unavailable: unavailable, Refused: refuseAnswer,
	})
	if err != nil {
		h.guard.Close()
		return nil, err
	}
	h.core = core
	heldOver.observe(s.Metrics, s.Log, heldNames)
	running.observe(s.Metrics, s.Log, commandNames)
	return h, nil
}

// Close writes what is left of the querylog and closes the connections.
func (h *Handler) Close() error {
	defer h.cluster.Close()
	return h.core.Close()
}

// ServeHTTP passes r to the API server with the one path the gateway read, or
// refuses it.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, ok := pathOf(r)
	t := targetOf(path)
	switch {
	case !ok:
		h.refuse(w, r, http.StatusBadRequest, reasonBadRequest, errAmbiguousPath)
	case h.refused != nil:
		h.refuse(w, r, http.StatusForbidden, reasonForbidden, "werbot: "+h.refused.Error())
	case upgrades(r):
		h.upgrade(w, r, path)
	case nodeRefused(r.Method, t):
		h.refuse(w, r, http.StatusBadRequest, reasonBadRequest, errNodePath)
	default:
		h.serve(w, r, path, t)
	}
}

// serve hands r with the canonical path, which names t, to the core. An answer without an end has
// no write deadline and a line of its own at the start.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request, path string, t target) {
	ctx, st := r.Context(), newStream(r.Method, t, r.URL.Query())
	if st != nil {
		ctx = context.WithValue(ctx, streamKey{}, st)
	}
	if t.relayed() {
		ctx = context.WithValue(ctx, relayedKey{}, true)
	}
	r = r.WithContext(ctx) // a copy: r is the caller's
	u := *r.URL
	u.Path, u.RawPath = path, ""
	r.URL = &u
	if h.filter != nil {
		r.Header = askJSON(r.Header)
	}
	if st != nil && st.endless {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{}) // a writer without one has no deadline to lift
		h.guard.Log(h.line("stream_start", r))
		if st.mode == httpproxy.StreamLines {
			w = &watchWriter{ResponseWriter: w, events: &st.events}
		}
	}
	h.core.ServeHTTP(w, r)
}

// pathOf is the one path r names; false for a target that is no path of this
// server (a CONNECT, "*", an absolute URL) or could be read in two ways.
func pathOf(r *http.Request) (string, bool) {
	if u := r.URL; r.Method == http.MethodConnect || u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.Path == "" {
		return "", false
	}
	return httpproxy.CanonicalPath(r.URL.EscapedPath())
}

// upgrades reports a request that asks to switch protocols or names one to
// switch to.
func upgrades(r *http.Request) bool {
	return len(r.Header["Upgrade"]) > 0 || connectionUpgrade(r)
}

func connectionUpgrade(r *http.Request) bool {
	return httpguts.HeaderValuesContainsToken(r.Header["Connection"], "Upgrade")
}

// refuse answers r in place of the API server and writes its line.
func (h *Handler) refuse(w http.ResponseWriter, r *http.Request, code int, reason, message string) {
	e := h.line("request", r)
	e.Decision, e.Status, e.Error, e.Impersonated = "deny", code, message, nil
	h.guard.Log(e)
	writeStatus(w, code, reason, message)
}

// line is a querylog line of r that the core does not write.
func (h *Handler) line(kind string, r *http.Request) dbproxy.Entry {
	path := h.session.Secret.Redact(cmp.Or(r.URL.EscapedPath(), r.URL.Opaque)) // before the cut, which could leave half a value
	e := dbproxy.JournalEntry(kind, dbproxy.Op{Text: r.Method + " " + path}, dbproxy.Verdict{}, time.Since(h.t0))
	e.Method, e.Host, e.Path, e.Impersonated = r.Method, dbproxy.LogText(r.Host), dbproxy.LogText(path), h.acts
	return e
}

// annotate completes the line the core has for r. A request the core refused acts
// as nobody.
func (h *Handler) annotate(r *http.Request, e *dbproxy.Entry) {
	if e.Decision != "deny" {
		e.Impersonated = h.acts
	}
	if st := streamOf(r.Context()); st != nil {
		e.FramesOut = st.events.n
	}
	if e.Body != "" {
		e.Body = journalBody(r, e.Body)
	}
}
