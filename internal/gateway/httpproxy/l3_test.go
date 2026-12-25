package httpproxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// The policy sees the fields of the request that goes out: the canonical
// path, which is what the upstream gets, and the keys of the query.
func TestL3RequestContext(t *testing.T) {
	u := newUpstream(t, nil)
	pdp := &policy{rule: allowAll}
	p, rec := l3Proxy(t, u, "grafana", pdp, gateway.SessionHooks{}, Config{})

	r1 := get("/api//y/../x?b=1&a=2&b=3")
	r1.URL.Scheme, r1.URL.Host = "", "" // as a server reads it: only Host names the application
	require.Equal(t, http.StatusOK, do(p, r1).Code)
	r := pdp.decided()[0]
	assert.Equal(t, "site.query", r.Action)
	assert.Equal(t, []string{"read"}, r.Classes)
	assert.Equal(t, "GET /api/x?a=2&b=1&b=3", r.Command)
	assert.Equal(t, map[string]any{
		"method": "GET", "host": "grafana.apps.example.test", "path": "/api/x", "raw_path": "/api//y/../x",
		"query_keys": []string{"a", "b"}, "content_type": "", "content_length": int64(0), "is_websocket": false, "grpc_method": "",
	}, r.Query)
	assert.Equal(t, "/api/x?b=1&a=2&b=3", u.last(t).RequestURI, "the checked path, the query as sent")

	// The class follows the canonical path, whatever the spelling.
	require.Equal(t, http.StatusOK, do(p, get("/api/x/../admin/users")).Code)
	assert.Equal(t, []string{"admin"}, pdp.decided()[1].Classes)
	assert.Equal(t, "/api/admin/users", u.last(t).RequestURI)

	post := post("/api/x", "Application/JSON; charset=utf-8", `{}`)
	post.ContentLength = -1
	require.Equal(t, http.StatusOK, do(p, post).Code)
	q := pdp.decided()[2].Query
	assert.Equal(t, "application/json", q["content_type"])
	assert.Equal(t, int64(-1), q["content_length"], "an unknown length")

	es := lines(t, p, rec)
	require.Len(t, es, 3)
	assert.Equal(t, []string{"admin"}, es[1].Classes)
	assert.Equal(t, []string{"binding:b"}, es[1].PolicyIDs)
	assert.Equal(t, "b=***&a=***&b=***", es[0].Query, "the line masks the query")
	assert.Equal(t, "GET /api/x", es[0].Text)
}

func TestGRPCMethodContext(t *testing.T) {
	u := newUpstream(t, nil)
	pdp := &policy{rule: allowAll}
	p, _ := l3Proxy(t, u, "", pdp, gateway.SessionHooks{}, Config{})
	require.Equal(t, http.StatusOK, do(p, post("/pkg.Svc/Get", "application/grpc+proto", "x")).Code)
	r := pdp.decided()[0]
	assert.Equal(t, "/pkg.Svc/Get", r.Query["grpc_method"])
	assert.Equal(t, []string{"write"}, r.Classes)
}

// A denied request is answered in JSON, never reaches the upstream and is
// logged with its class and the policy that denied it.
func TestDenyResponse(t *testing.T) {
	u := newUpstream(t, nil)
	p, rec := l3Proxy(t, u, "grafana", &policy{rule: denyClass("admin")}, gateway.SessionHooks{}, Config{})
	require.Equal(t, http.StatusOK, do(p, get("/api/health")).Code, "positive control")

	b := refusalOf(t, do(p, request(http.MethodPost, "/api/admin/users")), http.StatusForbidden)
	assert.Equal(t, ErrorBody{Error: "werbot: request denied: no", Classes: []string{"admin"}}, b)
	assert.Equal(t, 1, u.calls(), "a denied request never reaches the upstream")

	es := lines(t, p, rec)
	require.Len(t, es, 2)
	assert.Equal(t, "allow", es[0].Decision)
	assert.Equal(t, "deny", es[1].Decision)
	assert.Equal(t, []string{"admin"}, es[1].Classes)
	assert.Equal(t, []string{"rule:deny"}, es[1].PolicyIDs)
	assert.Equal(t, http.StatusForbidden, es[1].Status)
	assert.Equal(t, "werbot: request denied: no", es[1].Error)
}

// While no rule applies a path goes out as it came and nothing is decided or
// read; the line still has its class. A rule that comes makes the same path
// ambiguous.
func TestFreeSessionKeepsPath(t *testing.T) {
	u := newUpstream(t, nil)
	pdp := &policy{}
	p, rec := l3Proxy(t, u, "digitalocean", pdp, gateway.SessionHooks{}, Config{})

	require.Equal(t, http.StatusOK, do(p, get("/objects/a%2Fb")).Code)
	assert.Equal(t, "/objects/a%2Fb", u.last(t).RequestURI)
	require.Equal(t, http.StatusOK, do(p, get("/v2/databases/1/users")).Code)
	big := post("/v2/droplets/1/actions", "application/json", strings.Repeat("x", MaxPolicyBody+1))
	require.Equal(t, http.StatusOK, do(p, big).Code, "a free session has no bound on the body")
	require.Equal(t, http.StatusOK, do(p, get("/v2/droplets?a=%zz")).Code)
	assert.Empty(t, pdp.decided())

	pdp.set(allowAll)
	w := do(p, get("/objects/a%2Fb"))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, errAmbiguousPath+"\n", w.Body.String())
	assert.Equal(t, 4, u.calls())

	es := lines(t, p, rec)
	require.Len(t, es, 5)
	assert.Equal(t, []string{"opaque"}, es[0].Classes, "a path with two readings")
	assert.Equal(t, []string{"secrets"}, es[1].Classes)
	assert.Equal(t, []string{"opaque"}, es[2].Classes, "the body was not read")
	assert.Equal(t, []string{"opaque"}, es[3].Classes, "a query that does not parse, which the line does not show")
	for i, want := range []string{"allow", "allow", "allow", "allow", "deny"} {
		assert.Equal(t, want, es[i].Decision, i)
	}
}

// A rule added while the session is open applies to its next request.
func TestRuleAppliesToOpenSession(t *testing.T) {
	u := newUpstream(t, nil)
	pdp := &policy{}
	p, _ := l3Proxy(t, u, "grafana", pdp, gateway.SessionHooks{}, Config{})
	require.Equal(t, http.StatusOK, do(p, get("/api/admin/users")).Code)
	pdp.set(denyClass("admin"))
	refusalOf(t, do(p, get("/api/admin/users")), http.StatusForbidden)
	assert.Equal(t, 1, u.calls())
	pdp.set(allowAll)
	require.Equal(t, http.StatusOK, do(p, get("/api/admin/users")).Code)
}

// A checked request goes out without the headers that name another method or
// path, in any spelling; a free session keeps them.
func TestMethodOverrideStripped(t *testing.T) {
	u := newUpstream(t, nil)
	pdp := &policy{}
	p, _ := l3Proxy(t, u, "", pdp, gateway.SessionHooks{}, Config{})
	names := []string{"X-HTTP-Method-Override", "X-HTTP-Method", "X-Method-Override", "X-Original-URL", "X-Rewrite-URL"}
	send := func() http.Header {
		r := request(http.MethodPost, "/x")
		r.Header.Set("X-Custom", "kept")
		for _, n := range names {
			for _, v := range variants(n) {
				r.Header[v] = []string{"/other"}
			}
		}
		require.Equal(t, http.StatusOK, do(p, r).Code)
		h := u.last(t).Header
		assert.Equal(t, "kept", h.Get("X-Custom"))
		return h
	}
	free := send()
	for _, n := range names {
		assert.Equal(t, "/other", free.Get(n), "positive control: a free session")
	}
	pdp.set(allowAll)
	for name, vs := range send() {
		assert.NotContains(t, vs, "/other", name)
	}
}

// The upstream gets the one content type the policy read, also when the
// client marks the header as one of the connection.
func TestCheckedContentType(t *testing.T) {
	u := newUpstream(t, nil)
	pdp := &policy{rule: allowAll}
	p, _ := l3Proxy(t, u, "", pdp, gateway.SessionHooks{}, Config{})
	r := post("/x", "text/plain", "x")
	r.Header["Content-Type"] = []string{"text/plain", "application/grpc"}
	r.Header.Set("Connection", "Content-Type")
	require.Equal(t, http.StatusOK, do(p, r).Code)
	assert.Equal(t, "text/plain", pdp.decided()[0].Query["content_type"])
	assert.Equal(t, []string{"text/plain"}, u.last(t).Header["Content-Type"])
}

// The headers the proxy reads to decide reach the upstream of a checked
// session in one spelling only; a free session keeps the others.
func TestSecondSpellingStripped(t *testing.T) {
	u := newUpstream(t, nil)
	pdp := &policy{}
	p, _ := l3Proxy(t, u, "", pdp, gateway.SessionHooks{}, Config{})
	names := []string{"Content-Type", "Content-Encoding", "Content-Length", "Transfer-Encoding"}
	respelled := func() (got []string) {
		r := post("/x", "text/plain", "x")
		r.Header.Set("Content-Encoding", "br")
		r.Header.Set("X_Custom", "kept")
		for _, n := range names {
			r.Header.Set(strings.ReplaceAll(n, "-", "_"), "other")
		}
		require.Equal(t, http.StatusOK, do(p, r).Code)
		h := u.last(t).Header
		assert.Equal(t, "text/plain", h.Get("Content-Type"))
		assert.Equal(t, "br", h.Get("Content-Encoding"))
		assert.Equal(t, "kept", h.Get("X_Custom"))
		for k, vs := range h {
			if vs[0] == "other" {
				got = append(got, k)
			}
		}
		return got
	}
	assert.Len(t, respelled(), len(names), "positive control: a free session")
	pdp.set(allowAll)
	assert.Empty(t, respelled())
}

// Two presets give one text their own classes, checked or only logged.
func TestLogClassesPreset(t *testing.T) {
	u := newUpstream(t, nil)
	for _, c := range []struct{ preset, class string }{{"grafana", "admin"}, {"", "read"}, {"grafana", "admin"}} {
		p, rec := l3Proxy(t, u, c.preset, &policy{}, gateway.SessionHooks{}, Config{})
		require.Equal(t, http.StatusOK, do(p, get("/api/admin/users")).Code)
		assert.Equal(t, []string{c.class}, lines(t, p, rec)[0].Classes, c.preset)
	}
}

// A WebSocket upgrade is a write the policy sees as one; denied, it never
// reaches the upstream.
func TestWebSocketChecked(t *testing.T) {
	u := newUpstream(t, echoWS)
	pdp := &policy{rule: allowAll}
	a := &approver{granted: map[string]bool{}}
	p, _ := l3Proxy(t, u, "", pdp, gateway.SessionHooks{Limits: agent, Approver: a}, Config{AllowWebSocket: true})
	srv, _ := wsFront(t, p)
	dial := func() int {
		c, status, err := dialWS(t.Context(), wsURL(srv), nil)
		if err == nil {
			_ = c.CloseNow()
		}
		return status
	}
	require.Equal(t, http.StatusSwitchingProtocols, dial())
	r := pdp.decided()[0]
	assert.Equal(t, true, r.Query["is_websocket"])
	assert.Equal(t, []string{"write"}, r.Classes)

	pdp.set(denyClass("write"))
	assert.Equal(t, http.StatusForbidden, dial())
	pdp.set(askFor("write"))
	assert.Equal(t, http.StatusForbidden, dial(), "not before its approval")
	assert.Equal(t, 1, u.calls())
	a.granted["GET / websocket"] = true
	assert.Equal(t, http.StatusSwitchingProtocols, dial())
}

// An agent's request whose class cannot be read is denied as opaque.
func TestAgentOpaqueDenied(t *testing.T) {
	u := newUpstream(t, nil)
	p, _ := l3Proxy(t, u, "digitalocean", &policy{rule: denyClass("opaque")}, gateway.SessionHooks{Limits: agent}, Config{})
	require.Equal(t, http.StatusOK, do(p, post("/v2/droplets/1/actions", "application/json", `{"type":"snapshot"}`)).Code, "positive control")
	b := refusalOf(t, do(p, post("/v2/droplets/1/actions", "application/json", `not json`)), http.StatusForbidden)
	assert.Equal(t, []string{"opaque"}, b.Classes)
	b = refusalOf(t, do(p, get("/v2/droplets?a=%zz")), http.StatusForbidden)
	assert.Equal(t, []string{"opaque"}, b.Classes, "a query that does not parse")
	assert.Equal(t, 1, u.calls())
}

// The requests of one session are decided each on its own while they run in
// parallel.
func TestParallelRequestsChecked(t *testing.T) {
	u := newUpstream(t, nil)
	p, _ := l3Proxy(t, u, "grafana", &policy{rule: denyClass("admin")}, gateway.SessionHooks{}, Config{})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { assert.Equal(t, http.StatusOK, do(p, get("/api/x")).Code) })
		wg.Go(func() { assert.Equal(t, http.StatusForbidden, do(p, get("/api/admin/x")).Code) })
	}
	wg.Wait()
	assert.Equal(t, 32, u.calls())
}

// A credential value in a denied request reaches neither the answer nor the
// line; the values of the query and the body never enter the line.
func TestL3SecretsNotExposed(t *testing.T) {
	const marker = "rt-k2-secret"
	u := newUpstream(t, nil)
	p, rec := l3Proxy(t, u, "digitalocean", &policy{rule: denyClass("destructive")}, gateway.SessionHooks{},
		Config{Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte(marker)})})
	require.Equal(t, http.StatusOK, do(p, get("/v2/droplets")).Code, "positive control")
	w := do(p, post("/v2/droplets/"+marker+"/actions?k="+marker, "application/json", `{"type":"rebuild","p":"`+marker+`"}`))
	refusalOf(t, w, http.StatusForbidden)
	assert.False(t, strings.Contains(w.Body.String(), marker), "the answer has the credential")
	es := lines(t, p, rec)
	require.Len(t, es, 2)
	line, err := json.Marshal(es[1])
	require.NoError(t, err)
	assert.False(t, strings.Contains(string(line), marker), "the line has the credential")
	assert.Equal(t, []string{"destructive"}, es[1].Classes)
}
