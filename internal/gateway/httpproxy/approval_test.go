package httpproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

type waitFunc = func(context.Context, gateway.ApprovalInput, func(id, url string, timeout time.Duration) error) error

// waits is the Approve hook of a person: ask decides once the ticket is told.
func waits(ask func(ctx context.Context, command string) error) waitFunc {
	return func(ctx context.Context, in gateway.ApprovalInput, notify func(id, url string, timeout time.Duration) error) error {
		if err := notify("ap-1", "https://werbot.example.test/approvals/ap-1", time.Minute); err != nil {
			return err
		}
		return ask(ctx, in.Command)
	}
}

// A person's request waits: the upstream gets it only after the approval, and
// never when it is denied, times out, cannot be asked for or the client leaves.
func TestHumanApprovalWait(t *testing.T) {
	u := newUpstream(t, nil)
	var command string
	var calls int // of the upstream while the request waits
	answer := func(err error) waitFunc {
		return waits(func(_ context.Context, c string) error { command, calls = c, u.calls(); return err })
	}
	run := func(ctx context.Context, approve waitFunc) (code int, b ErrorBody, line dbproxy.Entry) {
		p, rec := l3Proxy(t, u, "digitalocean", &policy{rule: askFor("destructive")}, gateway.SessionHooks{Approve: approve}, Config{})
		w := do(p, request(http.MethodDelete, "/v2/droplets/1").WithContext(ctx))
		if w.Code != http.StatusOK {
			b = refusalOf(t, w, w.Code)
		}
		return w.Code, b, lines(t, p, rec)[0]
	}

	code, _, line := run(t.Context(), answer(nil))
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "DELETE /v2/droplets/1", command)
	assert.Zero(t, calls, "nothing is sent before the decision")
	assert.Equal(t, 1, u.calls())
	assert.Equal(t, "allow", line.Decision)

	for _, c := range []struct {
		name string
		err  error
		code int
		text string
	}{
		{"denied", gateway.ErrApprovalDenied, http.StatusForbidden, "werbot: approval denied"},
		{"timed out", gateway.ErrApprovalTimeout, http.StatusForbidden, "werbot: approval timed out"},
		{"too many", gateway.ErrTooManyApprovals, http.StatusForbidden, "werbot: request not run: too many approval requests, try again in a minute"},
		{"server away", gateway.ErrNotReady, http.StatusServiceUnavailable, "werbot: approval unavailable, try again later"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, b, line := run(t.Context(), answer(c.err))
			assert.Equal(t, c.code, code)
			assert.Equal(t, c.text, b.Error)
			assert.Equal(t, []string{"destructive"}, b.Classes)
			assert.Equal(t, "deny", line.Decision)
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	code, _, line = run(ctx, waits(func(ctx context.Context, _ string) error {
		cancel() // the client leaves, or the session ends
		<-ctx.Done()
		return ctx.Err()
	}))
	assert.Equal(t, http.StatusServiceUnavailable, code, "never an empty 200")
	assert.Equal(t, "deny", line.Decision)
	assert.Equal(t, 1, u.calls(), "only the approved request reached the upstream")
}

// approver is the retry-mode hook: a command is approved once it is granted.
type approver struct {
	mu       sync.Mutex
	granted  map[string]bool
	commands []string
	err      error
}

func (a *approver) RequestApproval(_ context.Context, command string, _, _ []string) (gateway.ApprovalTicket, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.commands = append(a.commands, command)
	t := gateway.ApprovalTicket{ID: "ap-1", URL: "https://werbot.example.test/approvals/ap-1", Status: "pending"}
	if a.granted[command] {
		t.Status = "approved"
	}
	return t, a.err
}

// An agent's request is not held: it gets the approval's id, and the same
// request passes once approved. Another method, path, query or body asks again.
func TestAgentApprovalRetry(t *testing.T) {
	u := newUpstream(t, nil)
	a := &approver{granted: map[string]bool{}}
	hooks := gateway.SessionHooks{Limits: agent, Approver: a}
	pdp := &policy{rule: askFor("destructive")}
	p, rec := l3Proxy(t, u, "digitalocean", pdp, hooks, Config{})
	const path, body = "/v2/droplets/1/actions", `{"type":"rebuild","image":"a"}`
	send := func(path, body string) int { return do(p, post(path, "application/json", body)).Code }

	b := refusalOf(t, do(p, post(path, "application/json", body)), http.StatusForbidden)
	assert.Equal(t, ErrorBody{Error: dbproxy.RetryMessage("ap-1", "https://werbot.example.test/approvals/ap-1"),
		Classes: []string{"destructive"}, ApprovalID: "ap-1", ApprovalURL: "https://werbot.example.test/approvals/ap-1"}, b)
	want := sitequery.ApprovalText("POST /v2/droplets/1/actions body:type=rebuild", []byte(body))
	assert.Equal(t, []string{want}, a.commands)
	assert.Zero(t, u.calls())

	a.granted[want] = true
	require.Equal(t, http.StatusOK, send(path, body))
	assert.Equal(t, 1, u.calls())
	for _, r := range pdp.decided() {
		assert.Equal(t, "POST /v2/droplets/1/actions body:type=rebuild", r.Command, "the policy reads the text without the hash")
	}
	for name, code := range map[string]int{
		"another body":  send(path, `{"type":"rebuild","image":"b"}`),
		"another query": send(path+"?force=1", body),
		"another path":  send("/v2/droplets/2/actions", body),
	} {
		assert.Equal(t, http.StatusForbidden, code, name)
	}
	assert.Equal(t, 1, u.calls())

	a.err = errors.New("unreachable")
	b = refusalOf(t, do(p, post(path, "application/json", body)), http.StatusServiceUnavailable)
	assert.Equal(t, "werbot: approval unavailable, try again later", b.Error)
	assert.Equal(t, 1, u.calls())
	assert.Equal(t, []string{"destructive"}, lines(t, p, rec)[0].Classes)
}

// An answer that names an approval has its id in a header too, for a client that
// gets no body; every other answer has none.
func TestApprovalHeader(t *testing.T) {
	a := &approver{granted: map[string]bool{"HEAD /granted": true}}
	pdp := &policy{rule: askFor("read")}
	p, _ := l3Proxy(t, newUpstream(t, nil), "", pdp, gateway.SessionHooks{Limits: agent, Approver: a}, Config{})
	named := http.Header{"Werbot-Answer": {"gateway"}, "Werbot-Approval": {"ap-1"}}
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		w := do(p, request(method, "/x"))
		require.Equal(t, http.StatusForbidden, w.Code)
		assert.Equal(t, named, marks(w.Header()), method)
	}
	w := do(p, request(http.MethodHead, "/granted"))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, marks(w.Header()), "the application's answer")

	pdp.set(denyClass("read")) // the same request still waits for its approval
	w = do(p, request(http.MethodHead, "/x"))
	require.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, http.Header{"Werbot-Answer": {"gateway"}}, marks(w.Header()), "a denial names no approval")
}

// An approved request is decided again: a rule that came meanwhile denies it.
func TestApprovedDecidedAgain(t *testing.T) {
	for _, agentSession := range []bool{false, true} {
		u := newUpstream(t, nil)
		pdp := &policy{rule: askFor("destructive")}
		a := &approver{granted: map[string]bool{"DELETE /v2/droplets/1": true}}
		h := gateway.SessionHooks{Approver: a, Approve: waits(func(context.Context, string) error { return nil })}
		if agentSession {
			h.Limits = agent
		}
		p, _ := l3Proxy(t, u, "digitalocean", pdp, h, Config{})
		require.Equal(t, http.StatusOK, do(p, request(http.MethodDelete, "/v2/droplets/1")).Code, "positive control")
		again := pdp.decided()[1]
		assert.True(t, again.ApprovalGranted)
		assert.Equal(t, "/v2/droplets/1", again.Query["path"], "decided again with its fields")

		pdp.set(func(r gateway.AccessRequest) gateway.Decision {
			if r.ApprovalGranted {
				return gateway.Decision{Message: "frozen"}
			}
			return askFor("destructive")(r)
		})
		b := refusalOf(t, do(p, request(http.MethodDelete, "/v2/droplets/1")), http.StatusForbidden)
		assert.Equal(t, "werbot: request denied: frozen", b.Error)
		assert.Equal(t, 1, u.calls())
	}
}

// An approved request goes out with the query of its approval text; a query
// that does not parse goes out as the approvers saw it.
func TestApprovedQuerySent(t *testing.T) {
	u := newUpstream(t, nil)
	var command string
	h := gateway.SessionHooks{Approve: waits(func(_ context.Context, c string) error { command = c; return nil })}
	ask := func(r gateway.AccessRequest) gateway.Decision { return askFor(r.Classes[0])(r) }
	p, _ := l3Proxy(t, u, "", &policy{rule: ask}, h, Config{})

	require.Equal(t, http.StatusOK, do(p, get("/x?b=1&a=x%20y&&b=0")).Code)
	assert.Equal(t, "GET /x?a=x+y&b=1&b=0", command)
	assert.Equal(t, "/x?a=x+y&b=1&b=0", u.last(t).RequestURI)

	require.Equal(t, http.StatusOK, do(p, get("/x?b=1;c=2&a=3")).Code)
	assert.Equal(t, "GET /x query!b%3D1%3Bc%3D2%26a%3D3", command)
	assert.Equal(t, "/x?b=1;c=2&a=3", u.last(t).RequestURI)
}

// A rule on a query key sees it also in a query that does not parse, before
// and after the approval.
func TestQueryKeysOfUnreadableQuery(t *testing.T) {
	u := newUpstream(t, nil)
	h := gateway.SessionHooks{Approve: waits(func(context.Context, string) error { return nil })}
	pdp := &policy{rule: func(r gateway.AccessRequest) gateway.Decision {
		if slices.Contains(r.Query["query_keys"].([]string), "force") {
			return gateway.Decision{Message: "no force"}
		}
		return askFor("opaque")(r)
	}}
	p, _ := l3Proxy(t, u, "", pdp, h, Config{})
	require.Equal(t, http.StatusOK, do(p, get("/x?b=1;c=2&d%20e&f=%zz&g%zz=1&&b=3")).Code, "positive control")
	for _, r := range pdp.decided() {
		assert.Equal(t, []string{"b", "c", "d e", "f", "g%zz"}, r.Query["query_keys"])
	}
	for _, q := range []string{"force=1", "a=1;force=1", "force;a", "a;b&f%6Frce=1", "force=%zz"} {
		refusalOf(t, do(p, get("/x?"+q)), http.StatusForbidden)
	}
	assert.Equal(t, 1, u.calls())
}

// An approval covers a body only when the gateway read all of it.
func TestApprovalReadsWholeBody(t *testing.T) {
	var got string
	u := newUpstream(t, func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
	})
	var command string
	h := gateway.SessionHooks{Approve: waits(func(_ context.Context, c string) error { command = c; return nil })}
	pdp := &policy{rule: askFor("write")}
	p, _ := l3Proxy(t, u, "", pdp, h, Config{})

	body := strings.Repeat("x", MaxPolicyBody)
	require.Equal(t, http.StatusOK, do(p, post("/up", "application/octet-stream", body)).Code)
	assert.Equal(t, sitequery.ApprovalText("POST /up", []byte(body)), command)
	assert.True(t, got == body, "the upstream got other bytes")

	chunked := post("/up", "application/octet-stream", "12345")
	chunked.ContentLength = -1
	require.Equal(t, http.StatusOK, do(p, chunked).Code)
	last := pdp.decided()[len(pdp.decided())-1]
	assert.True(t, last.ApprovalGranted)
	assert.Equal(t, int64(5), last.Query["content_length"], "decided again with the length that goes out")
	assert.Equal(t, int64(5), u.last(t).ContentLength)
	n := u.calls()

	command = ""
	broken := post("/up", "application/octet-stream", "")
	broken.Body, broken.ContentLength = io.NopCloser(failing{}), -1
	refusalOf(t, do(p, broken), http.StatusBadRequest)
	b := refusalOf(t, do(p, post("/up", "application/octet-stream", body+"x")), http.StatusRequestEntityTooLarge)
	assert.Equal(t, "werbot: request body too large for policy check (1 MiB)", b.Error)
	assert.Empty(t, command, "no approval is asked for")
	assert.Equal(t, n, u.calls())
}
