package mcpserver

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

const (
	ticketID  = "a1"
	ticketURL = "https://werbot.test/requests?id=a1"
	retry     = "werbot: approval required a1: https://werbot.test/requests?id=a1; rerun after approval"
)

// ticket is the request a1 of the run for cloud.
func ticket(status string) *werbotv1.AccessRequest {
	return &werbotv1.AccessRequest{Id: ticketID, Kind: "command", ResourceName: "cloud", Command: "POST /x", Status: status, Url: ticketURL}
}

// TestHTTPRequestApprovalForms: every form of the gateway's refusal of a
// request that needs an approval is pending_approval with its id and link.
func TestHTTPRequestApprovalForms(t *testing.T) {
	for name, body := range map[string]string{
		"json":     `{"error":"` + retry + `","classes":["write"],"approval_id":"a1","approval_url":"` + ticketURL + `"}`,
		"prefixed": `{"message":"x","werbot_approval_id":"a1","werbot_approval_url":"` + ticketURL + `"}`,
		"text":     "<Error><Message>" + retry + "</Message></Error>",
		"status":   `{"kind":"Status","message":"werbot approval required: a1 ` + ticketURL + `"}`,
	} {
		for _, status := range []string{"pending", "approved"} { // approved: decided after the gateway answered
			a := siteAPI(t)
			a.requests = []*werbotv1.AccessRequest{ticket(status)}
			cs, _ := siteServer(t, a, newSite(t, func(w http.ResponseWriter, _ *http.Request) {
				refuseHTTP(w, body)
			}).dial)
			out := httpRequest(t, cs, map[string]any{"method": "POST"})
			assert.Equal(t, []any{"pending_approval", 403, ticketID, ticketURL}, []any{out.Status, out.HTTPStatus, out.ApprovalID, out.ApprovalURL}, name)
			assert.Equal(t, "waiting for an approval; call http_request again with the same resource, method, path, query and body once it is approved", out.Message)
			assert.Equal(t, "pending_approval", lastStatus(t, a), name)
		}
	}
}

// TestHTTPRequestApprovalNotOfRun: a refusal that names no open request of the
// run for the resource never becomes an approval to wait for.
func TestHTTPRequestApprovalNotOfRun(t *testing.T) {
	other := func(change func(*werbotv1.AccessRequest)) []*werbotv1.AccessRequest {
		r := ticket("pending")
		change(r)
		return []*werbotv1.AccessRequest{r}
	}
	body := `{"error":"` + retry + `","approval_id":"a1","approval_url":"` + ticketURL + `"}`
	for name, requests := range map[string][]*werbotv1.AccessRequest{
		"none":           nil,
		"other id":       other(func(r *werbotv1.AccessRequest) { r.Id = "a2" }),
		"other link":     other(func(r *werbotv1.AccessRequest) { r.Url = "https://werbot.test/requests?id=a2" }),
		"other resource": other(func(r *werbotv1.AccessRequest) { r.ResourceName = "srv" }),
		"other kind":     other(func(r *werbotv1.AccessRequest) { r.Kind = "access" }),
		"decided":        other(func(r *werbotv1.AccessRequest) { r.Status = "denied" }),
	} {
		a := siteAPI(t)
		a.requests = requests
		cs, _ := siteServer(t, a, newSite(t, func(w http.ResponseWriter, _ *http.Request) {
			refuseHTTP(w, body)
		}).dial)
		out := httpRequest(t, cs, map[string]any{"method": "POST"})
		assert.Equal(t, HTTPOutput{Status: "denied", HTTPStatus: 403, Body: body, Headers: out.Headers,
			Message: "the answer asks for an approval that is no open request of this run; check run_status"}, out, name)
	}
}

// TestHTTPRequestHeadApproval: an answer to HEAD has no body, so the gateway's
// header names the approval. Only its own answer with one id of an open request
// of the run for the resource makes the request wait; the agent never gets the
// header.
func TestHTTPRequestHeadApproval(t *testing.T) {
	const id, link = "01a29bac-98f9-720b-b199-a3da1cc85432", "https://werbot.test/requests?id=01a29bac"
	open := func(change func(*werbotv1.AccessRequest)) *werbotv1.AccessRequest {
		r := ticket("pending")
		r.Id, r.Url = id, link
		change(r)
		return r
	}
	same := func(*werbotv1.AccessRequest) {}
	const reason = "the gateway answered 403 Forbidden"
	for name, tc := range map[string]struct {
		mark, body string
		approval   []string
		request    *werbotv1.AccessRequest
		status     string
		message    string
	}{
		"pending":        {"gateway", "", []string{id}, open(same), "pending_approval", pendingRequest},
		"approved since": {"gateway", "", []string{id}, open(func(r *werbotv1.AccessRequest) { r.Status = "approved" }), "pending_approval", pendingRequest},
		"policy":         {"gateway", "", nil, open(same), "denied", reason}, // of the same request, which still waits
		"two ids":        {"gateway", "", []string{id, id}, open(same), "denied", reason},
		"no id":          {"gateway", "", []string{"a1"}, open(func(r *werbotv1.AccessRequest) { r.Id = "a1" }), "denied", reason},
		"other request":  {"gateway", "", []string{id}, open(func(r *werbotv1.AccessRequest) { r.Id = ticketID }), "denied", foreignRequest},
		"other resource": {"gateway", "", []string{id}, open(func(r *werbotv1.AccessRequest) { r.ResourceName = "srv" }), "denied", foreignRequest},
		"other kind":     {"gateway", "", []string{id}, open(func(r *werbotv1.AccessRequest) { r.Kind = "access" }), "denied", foreignRequest},
		"decided":        {"gateway", "", []string{id}, open(func(r *werbotv1.AccessRequest) { r.Status = "denied" }), "denied", foreignRequest},
		"a body counts":  {"gateway", `{"error":"no"}`, []string{id}, open(same), "denied", "no"},
		"no mark":        {"", "", []string{id}, open(same), "ok", ""},
		"other mark":     {"application", "", []string{id}, open(same), "ok", ""},
	} {
		method := "HEAD"
		if tc.body != "" {
			method = "GET"
		}
		a := siteAPI(t)
		a.requests = []*werbotv1.AccessRequest{tc.request}
		cs, _ := siteServer(t, a, newSite(t, func(w http.ResponseWriter, _ *http.Request) {
			if tc.mark != "" {
				w.Header().Set("Werbot-Answer", tc.mark)
			}
			w.Header()["Werbot-Approval"] = tc.approval
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, tc.body)
		}).dial)
		out := httpRequest(t, cs, map[string]any{"method": method})
		want := HTTPOutput{Status: tc.status, HTTPStatus: 403, Headers: out.Headers, Body: tc.body, Message: tc.message}
		if tc.status == "pending_approval" {
			want.ApprovalID, want.ApprovalURL = id, link
		}
		assert.Equal(t, want, out, name)
		assert.NotContains(t, out.Headers, "Werbot-Approval", name)
		assert.Equal(t, tc.status, lastStatus(t, a), name)
	}
}

// failingRequests is a RequestClient whose lists fail.
type failingRequests struct{ RequestClient }

func (failingRequests) ListRequests(context.Context, *connect.Request[werbotv1.ListRequestsRequest]) (*connect.Response[werbotv1.ListRequestsResponse], error) {
	return nil, connect.NewError(connect.CodeUnavailable, nil)
}

// TestHTTPRequestApprovalUnchecked: an approval that could not be checked is
// none.
func TestHTTPRequestApprovalUnchecked(t *testing.T) {
	a := siteAPI(t)
	a.requests = []*werbotv1.AccessRequest{ticket("pending")}
	b := newFakeBackend(a, nil)
	b.api.Requests = failingRequests{a}
	cs := connectServer(t, streamBackend{b, newSite(t, func(w http.ResponseWriter, _ *http.Request) {
		refuseHTTP(w, `{"error":"`+retry+`","approval_id":"a1","approval_url":"`+ticketURL+`"}`)
	}).dial}, ServerOptions{BeforeCall: withRun(uuid.New())})
	out := httpRequest(t, cs, nil)
	assert.Equal(t, []string{"denied", "", ""}, []string{out.Status, out.ApprovalID, out.ApprovalURL})
}

// TestHTTPRequestGatewayAnswers: only an answer that the gateway marks as its
// own is a refusal, an approval, a message or an advice to try again; the same
// answer of the application is the application's.
func TestHTTPRequestGatewayAnswers(t *testing.T) {
	sent := "; the request may have reached the application, check before sending it again"
	for name, tc := range map[string]struct {
		code               int
		method, retryAfter string
		body               string
		status, want       string
	}{
		"policy":      {403, "GET", "", `{"error":"werbot: request denied: \"no\" <x>","classes":["opaque"]}`, "denied", `werbot: request denied: "no" <x>`},
		"text":        {403, "GET", "", "werbot: websocket is not allowed\n", "denied", "werbot: websocket is not allowed"},
		"no text":     {403, "HEAD", "", "", "denied", "the gateway answered 403 Forbidden"},
		"approval":    {403, "GET", "", `{"error":"` + retry + `","approval_id":"a1","approval_url":"` + ticketURL + `"}`, "pending_approval", pendingRequest},
		"budget":      {429, "GET", "7", `{"error":"werbot: request budget exceeded"}`, "ok", "werbot: request budget exceeded; send the request again after 7 seconds"},
		"no service":  {503, "GET", "", `{"error":"werbot: approval unavailable, try again later"}`, "ok", "werbot: approval unavailable, try again later"},
		"not masked":  {502, "GET", "", `{"error":"werbot: response format gzip cannot be masked"}`, "ok", "werbot: response format gzip cannot be masked" + sent},
		"unavailable": {502, "POST", "", "werbot: upstream unavailable\n", "ok", "werbot: upstream unavailable" + sent},
	} {
		for mark, marked := range map[string]bool{"gateway": true, "": false, "application": false} {
			a := siteAPI(t)
			a.requests = []*werbotv1.AccessRequest{ticket("pending")}
			cs, _ := siteServer(t, a, newSite(t, func(w http.ResponseWriter, _ *http.Request) {
				if mark != "" {
					w.Header().Set("Werbot-Answer", mark)
				}
				w.Header().Set("Content-Type", "text/plain")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}).dial)
			res := callTool(t, cs, "http_request", siteArgs(map[string]any{"method": tc.method}))
			out, status, want := decode[HTTPOutput](t, res), tc.status, tc.want
			if !marked {
				status, want = "ok", ""
			}
			assert.Equal(t, []any{status, tc.code, want, tc.body}, []any{out.Status, out.HTTPStatus, out.Message, out.Body}, "%s, mark %q", name, mark)
			assert.Equal(t, status == "pending_approval", out.ApprovalID != "" || out.ApprovalURL != "", "%s, mark %q", name, mark)
			assert.Equal(t, tc.retryAfter, out.Headers["Retry-After"], name)
			assert.Equal(t, status, lastStatus(t, a), name)
			assert.NotContains(t, out.Headers, "Werbot-Answer")
		}
	}
}

// TestHTTPRequestMarkPlace: the mark counts once and in the head of the final
// answer; a second value, an informational answer or a trailer is not the
// gateway's.
func TestHTTPRequestMarkPlace(t *testing.T) {
	for name, tc := range map[string]struct {
		before, after func(http.Header)
		early         bool // before is the head of a 103
		status        string
	}{
		"once":          {before: func(h http.Header) { h.Set("Werbot-Answer", "gateway") }, status: "denied"},
		"twice":         {before: func(h http.Header) { h["Werbot-Answer"] = []string{"gateway", "gateway"} }, status: "ok"},
		"other second":  {before: func(h http.Header) { h["Werbot-Answer"] = []string{"gateway", "x"} }, status: "ok"},
		"informational": {before: func(h http.Header) { h.Set("Werbot-Answer", "gateway") }, early: true, status: "ok"},
		"trailer": {before: func(h http.Header) { h.Set("Trailer", "Werbot-Answer") },
			after: func(h http.Header) { h.Set("Werbot-Answer", "gateway") }, status: "ok"},
	} {
		cs, _ := siteServer(t, siteAPI(t), newSite(t, func(w http.ResponseWriter, _ *http.Request) {
			tc.before(w.Header())
			if tc.early {
				w.WriteHeader(http.StatusEarlyHints)
				clear(w.Header())
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"werbot: request denied: no"}`)
			if tc.after != nil {
				tc.after(w.Header())
			}
		}).dial)
		out := httpRequest(t, cs, nil)
		assert.Equal(t, []any{tc.status, 403, tc.status == "denied"}, []any{out.Status, out.HTTPStatus, out.Message != ""}, name)
	}
}

// TestHTTPRequestRetryAfter: the advice to try again takes only a number of
// seconds or an HTTP date.
func TestHTTPRequestRetryAfter(t *testing.T) {
	for value, want := range map[string]string{
		"7":                             "; send the request again after 7 seconds",
		"Tue, 22 Dec 2026 10:00:00 GMT": "; send the request again after Tue, 22 Dec 2026 10:00:00 GMT",
		strings.Repeat("0", 5000) + "7": "; send the request again after 7 seconds",
		"soon":                          "",
		"-1":                            "",
		strings.Repeat("9", 5000):       "",
	} {
		cs, _ := siteServer(t, siteAPI(t), newSite(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Werbot-Answer", "gateway")
			w.Header().Set("Retry-After", value)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"werbot: request budget exceeded"}`)
		}).dial)
		assert.Equal(t, "werbot: request budget exceeded"+want, httpRequest(t, cs, nil).Message, "%.40s", value)
	}
}
