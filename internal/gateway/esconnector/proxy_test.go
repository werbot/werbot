package esconnector

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// TestESBulkClassifiesEveryAction: one secret index in a _bulk body denies
// the whole request; the operation text carries {} for index sources.
func TestESBulkClassifiesEveryAction(t *testing.T) {
	es := startES(t, nil)
	pdp := denyClass("secrets")
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{PDP: pdp},
		cfg: func(c *elasticsearchv1.Config) { c.SecretTables = []string{"secret-*"} }})
	body := `{"index":{"_index":"logs"}}` + "\n" + `{"msg":"hello"}` + "\n" + `{"delete":{"_index":"secret-1","_id":"1"}}` + "\n"
	r := g.do(t, "POST", "/_bulk", body, "Content-Type", "application/x-ndjson")
	require.Equal(t, http.StatusForbidden, r.Status)
	assert.Empty(t, es.requests())
	text := pdp.Last(t).Command
	assert.Equal(t, "POST /_bulk\n"+`{"index":{"_index":"logs"}}`+"\n{}\n"+`{"delete":{"_index":"secret-1","_id":"1"}}`+"\n", text)
	assert.Contains(t, pdp.Last(t).Classes, "secrets")
}

// TestESScriptInBodyIsOpaque: a script in a search body is opaque.
func TestESScriptInBodyIsOpaque(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{PDP: denyClass("opaque")}})
	script := `{"query":{"script_score":{"query":{"match_all":{}},"script":{"source":"1"}}}}`
	require.Equal(t, http.StatusForbidden, g.do(t, "POST", "/logs/_search", script).Status)
	require.Equal(t, http.StatusOK, g.do(t, "POST", "/logs/_search", `{"query":{"match_all":{}}}`).Status)
	assert.Len(t, es.requests(), 1)
}

// TestESUnreadableBodyOpaque: a body the classifier cannot read (content
// type, any Content-Encoding value, two Content-Types) is [opaque] (Ruling G14).
func TestESUnreadableBodyOpaque(t *testing.T) {
	es := startES(t, nil)
	pdp := denyClass("opaque")
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}})
	body := `{"query":{"match_all":{}}}`
	for _, h := range [][]string{
		{"Content-Type", "application/cbor"},
		{"Content-Type", "application/x-www-form-urlencoded"},
		{"Content-Encoding", "gzip"},
		{"Content-Encoding", "identity", "Content-Encoding", "gzip"},
		{"Content-Type", "application/json", "Content-Type", "application/json"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), "POST", "http://127.0.0.1:9200/logs/_search", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		set := map[string]bool{}
		for i := 0; i+1 < len(h); i += 2 {
			if !set[h[i]] {
				req.Header.Del(h[i])
				set[h[i]] = true
			}
			req.Header.Add(h[i], h[i+1])
		}
		res, err := g.hc.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		assert.Equal(t, http.StatusForbidden, res.StatusCode, h)
		assert.Equal(t, []string{"opaque"}, pdp.Last(t).Classes, h)
	}
	require.Equal(t, http.StatusOK, g.do(t, "POST", "/logs/_search", body).Status)
	assert.Len(t, es.requests(), 1)
}

// TestESWildcardTouchesSecrets: through the real Guard, a read of all
// indices touches the secret tables (table "*", Ruling C16); a concrete
// other index does not.
func TestESWildcardTouchesSecrets(t *testing.T) {
	es := startES(t, nil)
	pdp := denyClass("secrets")
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{PDP: pdp},
		cfg: func(c *elasticsearchv1.Config) { c.SecretTables = []string{"secret-*"} }})
	for _, path := range []string{"/_search", "/_all/_search", "/logs-*/_search", "/secret-1/_search"} {
		require.Equal(t, http.StatusForbidden, g.do(t, "GET", path, "").Status, path)
		assert.Contains(t, pdp.Last(t).Classes, "secrets", path)
	}
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/logs/_search", "").Status)
	assert.NotContains(t, pdp.Last(t).Classes, "secrets")
}

// TestESSecurityPasswordMasked: passwords in _security bodies, and in
// bodies of a path the classifier cannot read, never reach the querylog or
// the approvers; the database gets the body as sent.
func TestESSecurityPasswordMasked(t *testing.T) {
	es := startES(t, nil)
	pdp := &connectortest.PDP{TextDependent: true} // two opaque requests: each one decided
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}})
	body := `{"password":"pw-` + marker + `","roles":["r"],"metadata":{"password_hash":"h-` + marker + `"}}`
	require.Equal(t, http.StatusOK, g.do(t, "PUT", "/_security/user/bob", body).Status)
	require.Equal(t, http.StatusOK, g.do(t, "POST", "/_security/user/bob/_password", `{"password":`).Status)
	if string(es.requests()[0].Body) != body {
		t.Fatal("the database did not get the body as sent")
	}
	assert.Equal(t, "PUT /_security/user/bob\n"+`{"password":"[masked]","roles":["r"],"metadata":{"password_hash":"[masked]"}}`, pdp.Requests()[0].Command)
	assert.Equal(t, "POST /_security/user/bob/_password\n[masked]", pdp.Last(t).Command)
	require.Equal(t, http.StatusOK, g.do(t, "PUT", "/_security//user/bob", `{"password":"pw-`+marker+`"}`).Status)
	assert.Equal(t, "PUT /_security//user/bob\n"+`{"password":"[masked]"}`, pdp.Last(t).Command, "an unreadable path is masked too")
	for _, l := range g.entries(t) {
		if strings.Contains(l.Text, marker) || strings.Contains(l.Full, marker) {
			t.Fatal("a password reached the querylog")
		}
	}
}

// fakeApprover answers every approval request with status.
type fakeApprover struct {
	mu     sync.Mutex
	status string
	texts  []string
}

func (a *fakeApprover) RequestApproval(_ context.Context, command string, _, _ []string) (gateway.ApprovalTicket, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.texts = append(a.texts, command)
	return gateway.ApprovalTicket{ID: "ap1", URL: "https://werbot.example/approvals/ap1", Status: a.status}, nil
}

func (a *fakeApprover) asked() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.texts)
}

func (a *fakeApprover) set(status string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status = status
}

// approveWrites asks for an approval of every write, allows it once granted.
func approveWrites() *connectortest.PDP {
	return &connectortest.PDP{Rule: func(r gateway.AccessRequest) gateway.Decision {
		if slices.Contains(r.Classes, "write") && !r.ApprovalGranted {
			return gateway.Decision{Obligations: []string{gateway.ObligationApproval}, Reasons: []string{"rule:w"}}
		}
		return gateway.Decision{Allow: true, Reasons: []string{"rule:w"}}
	}}
}

// TestESApprovalRerun: a write that needs an approval gets the retry text;
// once approved, the rerun reaches the database (Ruling C4).
func TestESApprovalRerun(t *testing.T) {
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) { esJSON(w, http.StatusCreated, `{"result":"created"}`) })
	ap := &fakeApprover{status: "pending"}
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{PDP: approveWrites(), Approver: ap}})
	gatewayAnswer(t, g.do(t, "PUT", "/logs/_doc/1", `{"a":1}`), 403,
		"werbot: approval required ap1: https://werbot.example/approvals/ap1; rerun after approval")
	assert.Empty(t, es.requests())
	ap.set("approved")
	require.Equal(t, http.StatusCreated, g.do(t, "PUT", "/logs/_doc/1", `{"a":1}`).Status)
	assert.Len(t, es.requests(), 1)
	assert.Equal(t, "-- database: \nPUT /logs/_doc/1\n"+`{"a":1}`, ap.asked()[0], "approvers read ApprovalText")
}

// TestESJournal: a request line of the fast path carries the text cut to
// 4096 bytes and the full text for the classes; a text past 1 MiB and an
// unreadable body are opaque without Full.
func TestESJournal(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{})
	long := `{"q":"` + strings.Repeat("x", 5000) + `"}`
	g.do(t, "POST", "/logs/_search", long)
	huge := `{"q":"` + strings.Repeat("y", 1<<20) + `"}`
	g.do(t, "POST", "/logs/_search", huge)
	g.do(t, "POST", "/logs/_search", `{"q":1}`, "Content-Type", "application/cbor")
	lines := g.entries(t)
	require.Len(t, lines, 3)
	assert.Equal(t, []string{"opaque"}, lines[2].Classes, "an unreadable body is opaque on the fast path too")
	assert.Len(t, lines[0].Text, 4096+len("…"))
	assert.True(t, strings.HasSuffix(lines[0].Text, "…"))
	assert.Equal(t, []string{"read"}, lines[0].Classes, "classified from Full")
	assert.Equal(t, []string{"logs"}, lines[0].Tables)
	assert.Empty(t, lines[1].Full)
	assert.Equal(t, []string{"opaque"}, lines[1].Classes)
}

// TestESForwardedAsClassified: the database gets exactly the method,
// escaped path, raw query and body the Guard judged (Ruling G14), also for
// escaped segments, unparsable query pairs and an empty query.
func TestESForwardedAsClassified(t *testing.T) {
	es := startES(t, nil)
	pdp := &connectortest.PDP{}
	for _, uri := range []string{"/%5Fsecurity/user/x?a=%zz", "/x?", "/logs/_doc/1?a=1;b=2", "/a%2Cb/_search?q=t%C3%A9st"} {
		g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{PDP: pdp}})
		body := `{"k":"v"}`
		r := g.raw(t, "PUT "+uri+" HTTP/1.1\r\nHost: 127.0.0.1:9200\r\nContent-Type: application/json\r\nContent-Length: 9\r\n\r\n"+body)
		require.Equal(t, http.StatusOK, r.Status, uri)
		got := es.requests()[len(es.requests())-1]
		assert.Equal(t, "PUT "+uri+"\n"+body, pdp.Last(t).Command, uri)
		assert.Equal(t, "PUT", got.Method, uri)
		assert.Equal(t, uri, got.URI, uri)
		assert.Equal(t, body, string(got.Body), uri)
	}
}
