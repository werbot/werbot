package httpproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// ownTransport is a transport of the caller: it notes what it carries and
// whether somebody closed its connections.
type ownTransport struct {
	http.RoundTripper
	carried int
	closed  bool
	err     error
}

func (o *ownTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	o.carried++
	if o.err != nil {
		return nil, o.err
	}
	return o.RoundTripper.RoundTrip(r)
}

func (o *ownTransport) CloseIdleConnections() { o.closed = true }

// Config.Transport carries the requests in place of the proxy's own transport,
// also to an https upstream without a TLS config, and stays open after Close.
func TestTransportOfCaller(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Got", r.Header.Get("Authorization")+r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	s, d := session(srv)
	cfg := Config{Upstream: mustURL(t, srv.URL), Guard: freeGuard(t, s),
		Injection: InjectionFor(gateway.Secret{Kind: "api_key", Value: []byte("tok")})}
	own, err := New(s, cfg)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadGateway, do(own, get("/x")).Code, "positive control: the proxy's own transport does not trust the certificate")
	require.Len(t, d.addrs, 1, "positive control: it goes through the dialer of the session")
	require.NoError(t, own.Close())

	tr := &ownTransport{RoundTripper: srv.Client().Transport}
	cfg.Transport, cfg.Guard = tr, freeGuard(t, s)
	p, err := New(s, cfg)
	require.NoError(t, err)
	w := do(p, get("/x"))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "Bearer tok/x", w.Header().Get("X-Got"), "the request is rewritten as for the own transport")
	assert.Equal(t, 1, tr.carried)
	assert.Len(t, d.addrs, 1, "the proxy dials nothing itself")

	tr.err = errors.New("dial tcp 192.0.2.7:443: refused")
	w = do(p, get("/x"))
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Equal(t, errUnavailable+"\n", w.Body.String(), "the answer has nothing of the error")
	require.NoError(t, p.Close())
	assert.False(t, tr.closed, "Close leaves the caller's transport open")
}

type annotateKey struct{}

// Annotate sees every line once, with the request it is of, and changes it
// before it is written; without it the line is as it was.
func TestAnnotate(t *testing.T) {
	u := newUpstream(t, nil)
	id := &dbproxy.Impersonation{User: "werbot:alice", UID: "u-1", Groups: []string{"devs"}}
	var seen []string
	annotate := func(r *http.Request, e *dbproxy.Entry) {
		seen = append(seen, r.Context().Value(annotateKey{}).(string)+" "+e.Path)
		e.Impersonated, e.Body, e.FramesOut = id, "", 3
	}
	run := func(annotate func(*http.Request, *dbproxy.Entry)) []dbproxy.Entry {
		p, rec := loggedProxy(t, u, Config{LogBodies: true, Annotate: annotate})
		for _, r := range []*http.Request{post("/in", "application/json", `{"n":1}`), request("OPTIONS", "/up")} {
			if r.Method == "OPTIONS" { // refused before the upstream is called
				r.Header.Set("Connection", "Upgrade")
			}
			do(p, r.WithContext(context.WithValue(r.Context(), annotateKey{}, r.Method)))
		}
		return lines(t, p, rec)
	}

	plain := run(nil)
	require.Len(t, plain, 2)
	assert.JSONEq(t, `{"n":1}`, plain[0].Body, "positive control: the body is logged")
	assert.Nil(t, plain[0].Impersonated)
	require.Equal(t, "deny", plain[1].Decision)

	got := run(annotate)
	require.Len(t, got, 2)
	assert.Equal(t, []string{"POST /in", "OPTIONS /up"}, seen)
	for i, e := range got {
		assert.Equal(t, id, e.Impersonated)
		assert.Empty(t, e.Body)
		assert.Equal(t, int64(3), e.FramesOut)
		assert.Equal(t, plain[i].Decision, e.Decision)
		assert.Equal(t, plain[i].Status, e.Status)
	}
}

// The line of a request that went out on an approval names it, of a person who
// waited and of an agent that asked again; no other line names one.
func TestApprovedRequestNamesApproval(t *testing.T) {
	const del = "/v2/droplets/1"
	var decision error
	a := &approver{granted: map[string]bool{}}
	person := gateway.SessionHooks{Approve: waits(func(context.Context, string) error { return decision })}
	for name, h := range map[string]gateway.SessionHooks{"person": person, "agent": {Limits: agent, Approver: a}} {
		t.Run(name, func(t *testing.T) {
			p, rec := l3Proxy(t, newUpstream(t, nil), "digitalocean", &policy{rule: askFor("destructive")}, h, Config{})
			decision, a.granted["DELETE "+del] = nil, true
			require.Equal(t, http.StatusOK, do(p, request(http.MethodDelete, del)).Code)
			require.Equal(t, http.StatusOK, do(p, get(del)).Code)
			decision, a.granted["DELETE "+del] = gateway.ErrApprovalDenied, false
			require.Equal(t, http.StatusForbidden, do(p, request(http.MethodDelete, del)).Code)
			var got []string
			for _, e := range lines(t, p, rec) {
				got = append(got, e.Decision+" "+e.Approval)
			}
			assert.Equal(t, []string{"allow ap-1", "allow ", "deny "}, got)
		})
	}
}
