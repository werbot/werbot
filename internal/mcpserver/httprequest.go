package mcpserver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

const (
	// mayHaveSent ends the message of a call whose answer did not come.
	mayHaveSent = "; the request may have reached the application, check before sending it again"

	pendingRequest = "waiting for an approval; call http_request again with the same resource, method, path, query and body once it is approved"
	foreignRequest = "the answer asks for an approval that is no open request of this run; check run_status"

	// answerMark is the header with the value gatewayMark on every answer the
	// gateway writes itself (httpproxy); it takes the header off the answers of
	// the application, which could write the same texts.
	answerMark, gatewayMark = "Werbot-Answer", "gateway"
	// approvalHeader is the id of the approval an answer with the mark names.
	approvalHeader = "Werbot-Approval"

	maxRequestHead  = 64 << 10 // what the gateway takes before a body
	maxAnswerHeader = 8 << 10  // bytes of a header value the agent gets
	maxMessage      = 1 << 10  // bytes of a text of the gateway in message
)

// answerHeaders are the only headers of an answer the agent gets.
var answerHeaders = []string{"Content-Type", "Content-Length", "Location", "Retry-After", "ETag"}

// defaultContentType is the content type of a body sent without one.
func defaultContentType(body string) string {
	if json.Valid([]byte(body)) {
		return "application/json"
	}
	return "text/plain; charset=utf-8"
}

// httpRequest sends in to in.Resource over the run's warm stream to it, where
// the gateway decides each request, within DefaultTimeout from the start of
// the call. Refused input opens no stream.
func (s *server) httpRequest(ctx context.Context, in HTTPInput) (HTTPOutput, string, error) {
	if err := in.validate(); err != nil {
		return HTTPOutput{}, "", err
	}
	run, err := mustRun(ctx)
	if err != nil {
		return HTTPOutput{}, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	r, err := s.cache.must(ctx, s.api.Resources, in.Resource)
	if err != nil {
		return HTTPOutput{}, "", err
	}
	req, err := in.request(r)
	if err != nil {
		return HTTPOutput{}, "", err
	}
	out, err := s.exchange(ctx, run, r.GetName(), req)
	return out, out.Status, err
}

// request is the HTTP request of in to r.
func (in HTTPInput) request(r *werbotv1.AccessibleResource) (*http.Request, error) {
	opt, ok := httpTypes[r.GetType()]
	if !ok {
		return nil, fmt.Errorf("resource %s does not accept http_request", r.GetName())
	}
	u, err := in.target(r.GetName(), opt)
	if err != nil {
		return nil, err
	}
	h, err := in.header()
	if err != nil {
		return nil, err
	}
	if err := in.setRole(h, r.GetType(), opt); err != nil {
		return nil, err
	}
	if h["User-Agent"] == nil {
		h["User-Agent"] = []string{""} // no name of a library
	}
	req := &http.Request{Method: in.Method, URL: u, Header: h}
	if in.Body != "" { // an empty reader would be a body of unknown length
		req.Body, req.ContentLength = io.NopCloser(strings.NewReader(in.Body)), int64(len(in.Body))
	}
	return req, nil
}

// exchange sends req to resource and reads its answer.
func (s *server) exchange(ctx context.Context, run uuid.UUID, resource string, req *http.Request) (HTTPOutput, error) {
	var raw bytes.Buffer
	if err := req.Write(&raw); err != nil {
		return HTTPOutput{}, err
	}
	if int64(raw.Len())-req.ContentLength > maxRequestHead {
		return HTTPOutput{}, errors.New("the path, the query and the headers exceed 64 KiB")
	}
	q := dbquery.Query{Resource: resource, Text: raw.String()}
	res, err := s.warm.Query(ctx, run, httpSession, q)
	for errors.Is(err, errStale) { // each stale stream is closed, a new one is never stale
		res, err = s.warm.Query(ctx, run, httpSession, q)
	}
	if err != nil && !errors.Is(err, errSpent) {
		return unanswered(ctx, err)
	}
	a := res.Rows[0][0].(httpAnswer)
	if a.status == http.StatusSwitchingProtocols {
		return HTTPOutput{Status: "error", HTTPStatus: a.status, Message: "upgrade responses are not supported"}, nil
	}
	return s.output(ctx, resource, a), nil
}

// unanswered is the outcome of a request without an answer because of err:
// the gateway's refusal of the stream, the end of the call's time, else the
// tool error; both say when the request may have gone out (sentError).
func unanswered(ctx context.Context, err error) (HTTPOutput, error) {
	if text, ok := errors.AsType[Refusal](err); ok && gatewayRefusals[string(text)] != "" {
		return HTTPOutput{Status: gatewayRefusals[string(text)], Message: string(text)}, nil
	}
	note := ""
	if _, sent := errors.AsType[sentError](err); sent {
		note = mayHaveSent
		err = errors.New("no answer: " + cutText(err.Error()) + note)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return HTTPOutput{Status: "error", Message: timedOut(DefaultTimeout).Message + note}, nil
	}
	return HTTPOutput{}, err
}

// output is a of resource as the agent gets it: of the headers only
// answerHeaders, and of those none over maxAnswerHeader.
func (s *server) output(ctx context.Context, resource string, a httpAnswer) HTTPOutput {
	out := HTTPOutput{Status: "ok", HTTPStatus: a.status, Truncated: a.cut}
	text := a.body
	if a.cut {
		text = wholeRunes(text)
	}
	if utf8.Valid(text) {
		out.Body = string(text)
	} else {
		out.BodyBase64 = base64.StdEncoding.EncodeToString(a.body)
	}
	if slices.Equal(a.header.Values(answerMark), []string{gatewayMark}) {
		s.explain(ctx, resource, &out, a)
	}
	for _, k := range answerHeaders {
		switch v := a.header.Get(k); {
		case v == "":
		case len(v) > maxAnswerHeader:
			out.Truncated = true
			out.Message = strings.TrimPrefix(out.Message+"; header "+k+" is left out: it is over 8 KiB", "; ")
		case out.Headers == nil:
			out.Headers = map[string]string{k: v}
		default:
			out.Headers[k] = v
		}
	}
	return out
}

// cutText is s with at most maxMessage bytes of it.
func cutText(s string) string {
	if len(s) <= maxMessage {
		return s
	}
	return string(wholeRunes([]byte(s[:maxMessage]))) + " [cut]"
}

// wholeRunes is b without an incomplete rune at its end.
func wholeRunes(b []byte) []byte {
	for i := len(b) - 1; i >= max(0, len(b)-utf8.UTFMax); i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}
	return b
}

// explain sets the status and the message of a, an answer the gateway gave in
// place of the application. An approval counts only when it is an open request
// of the run.
func (s *server) explain(ctx context.Context, resource string, out *HTTPOutput, a httpAnswer) {
	out.Message = cutText(cmp.Or(gatewayText(a.body), fmt.Sprintf("the gateway answered %d %s", a.status, http.StatusText(a.status))))
	if a.status == http.StatusBadGateway { // it comes after the request went out
		out.Message += mayHaveSent
	}
	out.Message += retryAdvice(a.header.Get("Retry-After"))
	if a.status != http.StatusForbidden {
		return
	}
	out.Status = "denied"
	id, url, ok := approvalFrom(a.body)
	if ids := a.header.Values(approvalHeader); len(a.body) == 0 && len(ids) == 1 && uuid.Validate(ids[0]) == nil { // HEAD
		id, ok = ids[0], true
	}
	if !ok {
		return
	}
	link, open := s.openRequest(ctx, id, resource)
	if !open || len(a.body) > 0 && url != link {
		out.Message = foreignRequest
		return
	}
	out.Status, out.Message, out.ApprovalID, out.ApprovalURL = "pending_approval", pendingRequest, id, link
}

// retryAdvice says when to send a request again by a Retry-After value; ""
// for one that is neither a number of seconds nor an HTTP date.
func retryAdvice(after string) string {
	const advice = "; send the request again after "
	if n, err := strconv.ParseUint(after, 10, 32); err == nil {
		return fmt.Sprintf("%s%d seconds", advice, n)
	}
	if at, err := http.ParseTime(after); err == nil {
		return advice + at.UTC().Format(http.TimeFormat)
	}
	return ""
}

// gatewayText is the text of an answer of the gateway: the error of its JSON,
// else the body itself.
func gatewayText(body []byte) string {
	var b struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &b) == nil {
		return b.Error
	}
	return strings.TrimSpace(string(body))
}

// approvalText finds the approval in a refusal that is not the gateway's
// JSON: its rerun text, or that of a Kubernetes Status.
var approvalText = regexp.MustCompile(`werbot: approval required ([^\s:]+): ([^\s;]+); rerun after approval|werbot approval required: ([^\s"<]+) ([^\s"<]+)`)

// approvalFrom is the approval a refused request needs, from the body of the
// refusal: the fields of its JSON (prefixed where the protocol has its own),
// else its text.
func approvalFrom(body []byte) (id, url string, ok bool) {
	var b struct {
		ID          string `json:"approval_id"`
		URL         string `json:"approval_url"`
		PrefixedID  string `json:"werbot_approval_id"`
		PrefixedURL string `json:"werbot_approval_url"`
	}
	_ = json.Unmarshal(body, &b) // not JSON: the text below
	id, url = cmp.Or(b.ID, b.PrefixedID), cmp.Or(b.URL, b.PrefixedURL)
	if m := approvalText.FindSubmatch(body); id == "" && m != nil {
		id, url = cmp.Or(string(m[1]), string(m[3])), cmp.Or(string(m[2]), string(m[4]))
	}
	return id, url, id != ""
}

// openRequest is the link of the approval id when it is a request of the run
// for an operation on resource that is pending or was approved since (an agent
// token lists only those of its run); false for any other and a failed read.
func (s *server) openRequest(ctx context.Context, id, resource string) (link string, ok bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), confirmWait)
	defer cancel()
	// ponytail: one page of the newest 200 requests of the run
	res, err := s.api.Requests.ListRequests(ctx, connect.NewRequest(&werbotv1.ListRequestsRequest{PageSize: 200}))
	if err != nil {
		return "", false
	}
	for _, r := range res.Msg.GetRequests() {
		if r.GetId() == id && r.GetKind() == "command" && r.GetResourceName() == resource && (r.GetStatus() == "pending" || r.GetStatus() == "approved") {
			return r.GetUrl(), true
		}
	}
	return "", false
}
