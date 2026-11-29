package esconnector

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"strconv"
	"sync"
	"time"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// maxBody is the longest request body the gateway reads (and buffers).
const maxBody = 48 << 20

// maxLogText bounds the text of a querylog line; maxLogSuffix ends a cut one.
const (
	maxLogText   = 4096
	maxLogSuffix = "…"
)

// clientHeaders are the request headers the database never gets: those a
// client logs in or changes user with (the database gets only the
// session's or write credential's login), and the idempotency keys that
// make http.Transport resend a request on a failed reused connection
// (Ruling T9-c: a write runs once).
var clientHeaders = []string{"Authorization", "Proxy-Authorization", "Es-Security-Runas-User", "Es-Secondary-Authorization",
	"Idempotency-Key", "X-Idempotency-Key"}

// werbotHeader marks the gateway's own answers (Ruling G9).
const werbotHeader = "X-Werbot-Response"

const (
	msgUpgrade  = "werbot: protocol upgrade is not allowed"
	msgTooLarge = "werbot: request body exceeds 50331648 bytes"
	notApproved = "werbot: query denied: write not approved"
)

// opaqueClasses are the querylog classes of a request the classifier is
// not trusted with: an unreadable body, a text past sqlclass.MaxText.
var opaqueClasses = []string{"opaque"}

// ServeHTTP checks one request and proxies it once allowed: a browser
// request, an upgrade or CONNECT, or a body past maxBody are refused before anything
// else; the Guard then decides the request's operation (an approval in
// retry mode). The querylog gets every decided request.
func (c *session) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if refused(w, r) {
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	start := time.Now()
	op := operation(r, body)
	v, _ := c.g.Check(r.Context(), op) // never an error
	if !v.Allow && len(v.Obligations) > 0 {
		v = c.g.RetryApproval(r.Context(), op, v)
	}
	x := &exchange{c: c, e: c.entry(op, v, start), start: start}
	switch {
	case !v.Allow:
		x.refuse(w, deniedText(v))
	case v.ApprovalID != "" && c.h.Limits != nil:
		auth, ok := c.writeAuth(r.Context(), op, v)
		if !ok {
			x.refuse(w, notApproved)
			return
		}
		x.proxy(w, r, body, auth)
	default:
		x.proxy(w, r, body, c.auth)
	}
}

// refused answers a browser request or a foreign Host (403), an upgrade or
// CONNECT (400): no database operation.
func refused(w http.ResponseWriter, r *http.Request) bool {
	if err := dbproxy.CheckLocalHTTP(r); err != nil {
		answer(w, http.StatusForbidden, denyJSON(http.StatusForbidden, err.Error()))
		return true
	}
	if _, ok := r.Header["Upgrade"]; ok || r.Method == http.MethodConnect {
		answer(w, http.StatusBadRequest, denyJSON(http.StatusBadRequest, msgUpgrade))
		return true
	}
	return false
}

// readBody reads the whole body of r, up to maxBody; past it the client
// gets 413. A failed read answers nothing: the connection is gone.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.ContentLength > maxBody {
		answer(w, http.StatusRequestEntityTooLarge, denyJSON(http.StatusRequestEntityTooLarge, msgTooLarge))
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if _, over := errors.AsType[*http.MaxBytesError](err); over {
		answer(w, http.StatusRequestEntityTooLarge, denyJSON(http.StatusRequestEntityTooLarge, msgTooLarge))
	}
	return body, err == nil
}

// entry is the querylog line of op as v decided it, started at start. On
// the fast path (no classes) Full is the text the writer classifies, but
// for an opaque op or a text past sqlclass.MaxText (the buffer would pin
// it), which is [opaque].
func (c *session) entry(op dbproxy.Op, v dbproxy.Verdict, start time.Time) dbproxy.Entry {
	e := dbproxy.Entry{T: start.Sub(c.t0), Kind: "request", Text: op.Text, Classes: v.Classes, Tables: v.Tables,
		Decision: "allow", PolicyIDs: v.PolicyIDs}
	if len(e.Text) > maxLogText {
		e.Text = gateway.TruncateUTF8(e.Text, maxLogText) + maxLogSuffix
	}
	switch {
	case e.Classes != nil:
	case op.Opaque || len(op.Text) > sqlclass.MaxText:
		e.Classes = opaqueClasses
	default:
		e.Full = op.Text
	}
	return e
}

// deniedText is the client's text of a request the Guard denied; a pending
// approval's retry message goes as it is (Ruling C7).
func deniedText(v dbproxy.Verdict) string {
	if v.ApprovalID != "" {
		return v.Message
	}
	return "werbot: query denied: " + v.Message
}

// exchange is one allowed or refused request: its querylog line, written
// once when its reply ends.
type exchange struct {
	c      *session
	e      dbproxy.Entry
	start  time.Time
	body   []byte // the request body the database gets
	auth   string // the Authorization it gets
	status int
	logged bool
}

// refuse answers the gateway's 403 with reason and logs the request denied.
func (x *exchange) refuse(w http.ResponseWriter, reason string) {
	x.e.Decision = "deny"
	x.status = http.StatusForbidden
	answer(w, http.StatusForbidden, denyJSON(http.StatusForbidden, reason))
	x.log(0, "")
}

// proxy sends the request with body to the database with auth and streams
// its reply back, through the session's ReverseProxy: the server serves
// the requests of the one connection one at a time, so the proxy's hooks
// read the exchange from c.cur.
func (x *exchange) proxy(w http.ResponseWriter, r *http.Request, body []byte, auth string) {
	x.body, x.auth = body, auth
	x.c.cur = x
	defer func() { x.c.cur = nil }() // also when the proxy aborts a cut reply (http.ErrAbortHandler)
	x.c.rp.ServeHTTP(w, r)
}

// newProxy is the ReverseProxy of c: its hooks act on the current exchange.
func (c *session) newProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite:        func(pr *httputil.ProxyRequest) { c.rewrite(pr, c.cur.body, c.cur.auth) },
		Transport:      c.tr,
		FlushInterval:  -1,
		ModifyResponse: func(res *http.Response) error { return c.cur.response(res) },
		ErrorHandler:   func(w http.ResponseWriter, r *http.Request, err error) { c.cur.failed(w, r, err) },
		ErrorLog:       c.errLog,
		BufferPool:     copyBuffers{},
	}
}

// copyPool keeps the reply copy buffers of all sessions' proxies.
var copyPool = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// copyBuffers lends the proxy a copy buffer from copyPool.
type copyBuffers struct{}

func (copyBuffers) Get() []byte  { return *copyPool.Get().(*[]byte) }
func (copyBuffers) Put(b []byte) { copyPool.Put(&b) }

// rewrite addresses the database with the request's path and query as
// classified, replaces the client's login headers by auth and sends the
// read body. A bounded session asks for no compression: its limit and
// masking read the reply as decoded.
func (c *session) rewrite(pr *httputil.ProxyRequest, body []byte, auth string) {
	pr.SetURL(c.target)
	pr.Out.URL.RawQuery = pr.In.URL.RawQuery // as classified, unparsable parameters included
	for _, h := range clientHeaders {
		pr.Out.Header.Del(h)
	}
	if auth != "" {
		pr.Out.Header.Set("Authorization", auth)
	}
	if c.bound() >= 0 { // the bound and the masking count the reply as decoded
		pr.Out.Header.Del("Accept-Encoding")
	}
	pr.Out.Header.Del("Expect") // the body is read: the client has had its 100 Continue
	pr.Out.ContentLength, pr.Out.TransferEncoding, pr.Out.Body, pr.Out.GetBody = int64(len(body)), nil, nil, nil
	if len(body) > 0 {
		pr.Out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		pr.Out.Body, _ = pr.Out.GetBody()
	}
}

// failed answers a request the gateway could not complete: the agent's
// limit is a 403 of its own; any other failure (the database unreachable,
// a reply it cannot pass) is a 502 naming only the resource.
func (x *exchange) failed(w http.ResponseWriter, r *http.Request, err error) {
	if le, ok := errors.AsType[limitError](err); ok {
		x.status = http.StatusForbidden
		answer(w, http.StatusForbidden, denyJSON(http.StatusForbidden, le.Error()))
		x.log(0, le.Error())
		return
	}
	if r.Context().Err() == nil {
		slog.Warn("elasticsearch: request failed", "resource", x.c.s.Resource.Name, "error", x.c.s.Secret.Redact(err.Error()))
	}
	msg := "werbot: connection to " + x.c.s.Resource.Name + " failed"
	x.status = http.StatusBadGateway
	b, _ := json.Marshal(errorBody{Error: errorDetail{Type: "werbot_exception", Reason: msg}, Status: http.StatusBadGateway})
	answer(w, http.StatusBadGateway, b)
	x.log(0, msg)
}

// log writes the request's querylog line once: its reply's size and the
// error of a refused or failed one (a status ≥ 400 is "http <status>").
func (x *exchange) log(n int64, errText string) {
	if x.logged {
		return
	}
	x.logged = true
	x.e.Bytes, x.e.DurationUS = n, time.Since(x.start).Microseconds()
	switch {
	case errText != "":
		x.e.Error = errText
	case x.status >= http.StatusBadRequest:
		x.e.Error = "http " + strconv.Itoa(x.status)
	}
	x.c.g.Log(x.e)
}

// errorBody is the JSON of an Elasticsearch error.
type errorBody struct {
	Error  errorDetail `json:"error"`
	Status int         `json:"status"`
}

type errorDetail struct {
	RootCause []errorCause `json:"root_cause,omitempty"`
	Type      string       `json:"type"`
	Reason    string       `json:"reason"`
}

type errorCause struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

// denyJSON is the body of a refusal as Elasticsearch writes a
// security_exception.
func denyJSON(status int, reason string) []byte {
	cause := errorCause{Type: "security_exception", Reason: reason}
	b, _ := json.Marshal(errorBody{Error: errorDetail{RootCause: []errorCause{cause}, Type: cause.Type, Reason: reason}, Status: status})
	return b
}

// answer writes one of the gateway's own answers: JSON, marked as
// Elasticsearch's for clients that check, and as the gateway's (Rulings G9, G16).
func answer(w http.ResponseWriter, status int, body []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Elastic-Product", "Elasticsearch")
	h.Set(werbotHeader, "1")
	w.WriteHeader(status)
	_, _ = w.Write(body) //nolint:gosec // the gateway's JSON answer, served as application/json
}
