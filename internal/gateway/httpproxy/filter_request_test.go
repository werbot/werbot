package httpproxy

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

const filteredText = "werbot: output filter does not support websocket or grpc"

// framesRequests are requests whose answer is frames, each of the class write.
func framesRequests() map[string]func() *http.Request {
	upgrade := func(method string) func() *http.Request {
		return func() *http.Request {
			r := request(method, "/x")
			r.Header.Set("Connection", "keep-alive, Upgrade")
			r.Header.Set("Upgrade", "WebSocket")
			return r
		}
	}
	grpc := func(ctype string) func() *http.Request {
		return func() *http.Request { return post("/pkg.Service/Call", ctype, "x") }
	}
	return map[string]func() *http.Request{
		"websocket": upgrade(http.MethodGet), "websocket by HEAD": upgrade(http.MethodHead),
		"grpc": grpc("application/grpc"), "grpc in capitals": grpc(" Application/GRPC+proto; x=y"), "grpc-web": grpc("application/grpc-web-text"),
	}
}

// askFrames sends r through a session with hooks h under rule and returns the
// answer, its line and how many requests the application got.
func askFrames(t *testing.T, r *http.Request, rule rule, h gateway.SessionHooks) (ErrorBody, int, string, int) {
	t.Helper()
	u := newUpstream(t, nil)
	p, rec := l3Proxy(t, u, "", &policy{rule: rule}, h, Config{AllowWebSocket: true})
	w := do(p, r)
	var b ErrorBody
	if w.Code == http.StatusForbidden {
		b = refusalOf(t, w, w.Code)
	}
	require.NoError(t, p.Close())
	return b, w.Code, eventText(t, rec.Events()[0]), u.calls()
}

// Under the filter a request for frames is refused before the application is
// called, with or without a rule for the session; without one it goes out.
func TestOutputFilterFramesRequest(t *testing.T) {
	for name, r := range framesRequests() {
		for _, rule := range []rule{nil, allowAll} {
			_, status, _, calls := askFrames(t, r(), rule, gateway.SessionHooks{})
			assert.Equal(t, [2]int{http.StatusOK, 1}, [2]int{status, calls}, "positive control: no filter, "+name)
			for who, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
				h.RecordDenial = func(gateway.ApprovalInput) { t.Error("reported as a denial of the policy: " + name + " " + who) }
				b, status, line, calls := askFrames(t, r(), rule, h)
				assert.Equal(t, http.StatusForbidden, status, name+" "+who)
				assert.Equal(t, filteredText, b.Error, name+" "+who)
				assert.Zero(t, calls, name+" "+who)
				assert.Contains(t, line, `"decision":"deny"`, name+" "+who)
				assert.Contains(t, line, filteredText, name+" "+who)
			}
		}
	}
}

// A request for frames that the policy denies is denied by the policy, under the
// filter too: the answer, the line and the reported denial are those of a session
// without one.
func TestOutputFilterFramesDenied(t *testing.T) {
	for name, r := range framesRequests() {
		for who, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
			var denials int
			h.RecordDenial = func(gateway.ApprovalInput) { denials++ }
			b, _, line, calls := askFrames(t, r(), denyClass("write"), h)
			assert.Equal(t, ErrorBody{Error: "werbot: request denied: no", Classes: []string{"write"}}, b, name+" "+who)
			assert.Contains(t, line, "werbot: request denied: no", name+" "+who)
			assert.Contains(t, line, "rule:deny", name+" "+who)
			assert.Equal(t, 1, denials, name+" "+who)
			assert.Zero(t, calls, name+" "+who)
		}
	}
}

// No approval is asked for a request for frames under the filter: it would not
// go out with one either.
func TestOutputFilterFramesNoApproval(t *testing.T) {
	for name, r := range framesRequests() {
		asked := 0
		approve := waits(func(context.Context, string) error { asked++; return nil })
		_, _, _, calls := askFrames(t, r(), askFor("write"), gateway.SessionHooks{Approve: approve})
		require.Equal(t, [2]int{1, 1}, [2]int{asked, calls}, "positive control: a person without a filter, "+name)
		a := &approver{granted: map[string]bool{}}
		b, _, _, _ := askFrames(t, r(), askFor("write"), gateway.SessionHooks{Limits: agent, Approver: a})
		require.Equal(t, dbproxy.RetryMessage(b.ApprovalID, b.ApprovalURL), b.Error, "positive control: an agent without a filter, "+name)

		for who, h := range filterSessions(gateway.NewFilter(&panFilter{})) {
			asked, a = 0, &approver{granted: map[string]bool{}}
			h.Approve, h.Approver = approve, a
			h.RecordDenial = func(gateway.ApprovalInput) { t.Error("reported as a denial of the policy: " + name + " " + who) }
			b, status, line, calls := askFrames(t, r(), askFor("write"), h)
			assert.Equal(t, [3]int{http.StatusForbidden, 0, 0}, [3]int{status, asked, calls}, name+" "+who)
			assert.Empty(t, a.commands, name+" "+who)
			assert.Equal(t, ErrorBody{Error: filteredText}, b, name+" "+who)
			assert.Contains(t, line, `"decision":"deny"`, name+" "+who)
		}
	}
}
