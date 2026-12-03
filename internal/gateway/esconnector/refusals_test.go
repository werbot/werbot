package esconnector

import (
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// TestESOpaqueNotApprovable: a request whose body the gateway cannot read
// (an encoded body, a _security body the masker cannot decode) is never
// approved: its text is not the request, and a body masked whole keeps the
// classes of its path (privilege). The rule that asks for an
// approval of opaque denies it, the approvers and the database never see
// it; a readable body under an opaque path still gets its approval.
func TestESOpaqueNotApprovable(t *testing.T) {
	es := startES(t, nil)
	ap := &fakeApprover{status: "pending"}
	pdp := &connectortest.PDP{Rule: func(r gateway.AccessRequest) gateway.Decision {
		if slices.Contains(r.Classes, "opaque") && !r.ApprovalGranted {
			return gateway.Decision{Obligations: []string{gateway.ObligationApproval}, Reasons: []string{"rule:o"}}
		}
		return gateway.Decision{Allow: true, Reasons: []string{"rule:o"}}
	}, TextDependent: true}
	g := serveGW(t, es, gwOpts{hooks: gateway.SessionHooks{PDP: pdp, Approver: ap}})
	gatewayAnswer(t, g.do(t, "POST", "/logs/_search", `{"query":{"match_all":{}}}`, "Content-Encoding", "gzip"), 403,
		"werbot: query denied: not allowed (opaque)")
	gatewayAnswer(t, g.do(t, "PUT", "/_security/role/r", `{"cluster":["all"],`), 403,
		"werbot: query denied: not allowed (opaque, privilege)") // a body masked whole keeps the classes of its path
	assert.Empty(t, ap.asked(), "no approval of an unreadable body")
	assert.Empty(t, es.requests())

	gatewayAnswer(t, g.do(t, "PUT", "/_security//role/r", `{"cluster":["all"]}`), 403,
		"werbot: approval required ap1: https://werbot.example/approvals/ap1; rerun after approval")
	assert.Len(t, ap.asked(), 1, "a readable body is approvable")
}

// TestES1xxUnmarked: an informational reply of the database reaches the
// client without the gateway's mark (Ruling G9).
func TestES1xxUnmarked(t *testing.T) {
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Werbot-Response", "1")
		w.Header().Set("Link", "</a>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		esJSON(w, http.StatusOK, `{}`)
	})
	g := serveGW(t, es, gwOpts{})
	var hints []textproto.MIMEHeader
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
			if code == http.StatusEarlyHints {
				hints = append(hints, h)
			}
			return nil
		},
	})
	req, err := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:9200/logs/_search", http.NoBody)
	require.NoError(t, err)
	res, err := g.hc.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.Empty(t, res.Header.Values("X-Werbot-Response"))
	require.Len(t, hints, 1, "the 103 reaches the client")
	assert.Equal(t, "</a>; rel=preload", hints[0].Get("Link"))
	assert.Empty(t, hints[0].Values("X-Werbot-Response"), "a database 1xx is not the gateway's")
}

// TestESRefusalsLogged: an upgrade (400) and a body past maxBody (413) are
// refused before the Guard and logged denied with their text as the error.
func TestESRefusalsLogged(t *testing.T) {
	es := startES(t, nil)
	g := serveGW(t, es, gwOpts{})
	gatewayAnswer(t, g.do(t, "GET", "/", "", "Connection", "Upgrade", "Upgrade", "websocket"), 400, msgUpgrade)
	assert.Equal(t, []dbproxy.Entry{{Kind: "request", Decision: "deny", Error: msgUpgrade}}, untimed(g.entries(t)))

	g = serveGW(t, es, gwOpts{})
	gatewayAnswer(t, g.raw(t, "POST /logs/_doc HTTP/1.1\r\nHost: 127.0.0.1:9200\r\nContent-Type: application/json\r\nContent-Length: 50331649\r\n\r\n"),
		413, msgTooLarge)
	assert.Equal(t, []dbproxy.Entry{{Kind: "request", Decision: "deny", Error: msgTooLarge}}, untimed(g.entries(t)))
	assert.Empty(t, es.requests())
}

// untimed is es without their times.
func untimed(es []dbproxy.Entry) []dbproxy.Entry {
	for i := range es {
		es[i].T = 0
	}
	return es
}

// unstartedAnswer asserts the gateway's 502 of a session that could not
// start: it names the resource only.
func unstartedAnswer(t *testing.T, r reply) {
	t.Helper()
	require.Equal(t, http.StatusBadGateway, r.Status)
	require.JSONEq(t, `{"error":{"type":"werbot_exception","reason":"werbot: connection to es-test failed"},"status":502}`, r.Body)
	require.Equal(t, "1", r.Header.Get("X-Werbot-Response"))
}
