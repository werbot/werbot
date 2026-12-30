package esconnector

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"strconv"
	"sync"
	"time"

	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// maxBody is the longest request body the gateway reads (and buffers).
const maxBody = 48 << 20

// clientHeaders are the request headers the database never gets: those a
// client logs in or changes user with (the database gets only the
// session's or write credential's login), and the idempotency keys a
// transport takes as leave to resend a request (Ruling T9-c: a write runs
// once; the session's upstream sends no request twice).
var clientHeaders = []string{"Authorization", "Proxy-Authorization", "Es-Security-Runas-User", "Es-Secondary-Authorization",
	"Idempotency-Key", "X-Idempotency-Key"}

const (
	msgUpgrade  = "werbot: protocol upgrade is not allowed"
	msgTooLarge = "werbot: request body exceeds 50331648 bytes"
)

// opaqueClasses are the querylog classes of a request the classifier is
// not trusted with: an unreadable body, a text past sqlclass.MaxText.
var opaqueClasses = []string{"opaque"}

// ServeHTTP checks one request and proxies it once allowed: a browser
// request, an upgrade or CONNECT, or a body past maxBody are refused before anything
// else; the Guard then decides the request's operation (an approval in
// retry mode). The querylog gets every request.
func (c *session) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if status, msg := refusal(r); msg != "" {
		c.reject(w, status, msg)
		return
	}
	body, ok := c.readBody(w, r)
	if !ok {
		return
	}
	start := time.Now()
	op, sealed := operation(r, body)
	v := c.decide(r.Context(), op, sealed)
	x := &exchange{c: c, e: c.entry(op, v, start), start: start}
	switch {
	case !v.Allow:
		x.refuse(w, dbproxy.DeniedText(v))
	case v.ApprovalID != "" && c.h.Limits != nil:
		auth, ok := c.writeAuth(r.Context(), op, v)
		if !ok {
			x.refuse(w, dbproxy.NotApproved)
			return
		}
		x.proxy(w, r, body, auth)
	default:
		x.proxy(w, r, body, c.auth)
	}
}

// decide is the Guard's verdict on op, an approval in retry mode. No
// approval covers a sealed op (opaque or masked whole): its text is not the
// request (MongoDB and Redis parity).
func (c *session) decide(ctx context.Context, op dbproxy.Op, sealed bool) dbproxy.Verdict {
	v, _ := c.g.Check(ctx, op) // never an error
	switch {
	case v.Allow || len(v.Obligations) == 0:
		return v
	case sealed:
		return dbproxy.Refused(v, dbproxy.NotAllowed(v.Classes))
	}
	return c.g.RetryApproval(ctx, op, v)
}

// refusal is the status and text of a request refused before the Guard: a
// browser request or a foreign Host (403), an upgrade or CONNECT (400); ""
// for none.
func refusal(r *http.Request) (int, string) {
	if err := dbproxy.CheckLocalHTTP(r); err != nil {
		return http.StatusForbidden, err.Error()
	}
	if _, ok := r.Header["Upgrade"]; ok || r.Method == http.MethodConnect {
		return http.StatusBadRequest, msgUpgrade
	}
	return 0, ""
}

// reject answers a request refused before the Guard with status and msg
// and logs it denied: no database operation, no text.
func (c *session) reject(w http.ResponseWriter, status int, msg string) {
	deny(w, status, msg)
	c.g.Log(dbproxy.Entry{T: time.Since(c.t0), Kind: "request", Decision: "deny", Error: dbproxy.LogText(msg)})
}

// readBody reads the whole body of r, up to maxBody; past it the client
// gets 413. A failed read answers nothing: the connection is gone.
func (c *session) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.ContentLength > maxBody {
		c.reject(w, http.StatusRequestEntityTooLarge, msgTooLarge)
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if _, over := errors.AsType[*http.MaxBytesError](err); over {
		c.reject(w, http.StatusRequestEntityTooLarge, msgTooLarge)
	}
	return body, err == nil
}

// entry is the querylog line of op as v decided it, started at start. On
// the fast path (no classes) an opaque op or a text past sqlclass.MaxText
// (the buffer would pin it) is [opaque].
func (c *session) entry(op dbproxy.Op, v dbproxy.Verdict, start time.Time) dbproxy.Entry {
	e := dbproxy.JournalEntry("request", op, v, start.Sub(c.t0))
	if e.Classes == nil && (op.Opaque || len(op.Text) > sqlclass.MaxText) {
		e.Classes, e.Full = opaqueClasses, ""
	}
	return e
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
	deny(w, http.StatusForbidden, reason)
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
	x.c.rp.ServeHTTP(unmarked1xx{w}, r)
}

// unmarked1xx is the client's ResponseWriter of a proxied request: an
// informational (1xx) reply of the database, whose headers the proxy copies
// before ModifyResponse runs, loses the gateway's mark (Ruling G9).
type unmarked1xx struct{ http.ResponseWriter }

func (w unmarked1xx) WriteHeader(code int) {
	if code < http.StatusOK {
		w.Header().Del(connes.MarkHeader)
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap is the client's ResponseWriter, for http.ResponseController.
func (w unmarked1xx) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// newProxy is the ReverseProxy of c: its hooks act on the current exchange.
func (c *session) newProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite:        func(pr *httputil.ProxyRequest) { c.rewrite(pr, c.cur.body, c.cur.auth) },
		Transport:      c, // the database connection, with one retry of a refused login
		FlushInterval:  -1,
		ModifyResponse: func(res *http.Response) error { return c.cur.response(res) },
		ErrorHandler:   func(w http.ResponseWriter, r *http.Request, err error) { c.cur.failed(w, r, err) },
		ErrorLog:       c.errLog,
		BufferPool:     copyBuffers{},
	}
}

// copyBuf is the size of a reply copy buffer. Each buffer the proxy reads
// it writes as one write to the client, re-chunked for a chunked reply
// (three syscalls: the chunk header and the first bytes of the 4 KiB server
// buffer, the rest, the trailing CRLF on the flush), so the buffer sets the
// syscalls per byte of a large reply: 32 KiB made the relay a third of the
// direct throughput (hot-path stream budget). A buffer is lent only while a
// reply copies.
const copyBuf = 1 << 20

// copyPool keeps the reply copy buffers of all sessions' proxies.
var copyPool = sync.Pool{New: func() any { b := make([]byte, copyBuf); return &b }}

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
// a reply it cannot pass) is a 502 naming only the resource. Nobody reads
// the answer once the session is over: only the line is left.
func (x *exchange) failed(w http.ResponseWriter, r *http.Request, err error) {
	if le, ok := errors.AsType[limitError](err); ok {
		x.status = http.StatusForbidden
		deny(w, http.StatusForbidden, le.Error())
		x.log(0, le.Error())
		return
	}
	if r.Context().Err() != nil {
		x.log(0, dbproxy.NoReply)
		return
	}
	slog.Warn("elasticsearch: request failed", "resource", x.c.s.Resource.Name, "error", x.c.s.Secret.Redact(err.Error()))
	x.status = http.StatusBadGateway
	x.log(0, unreachable(w, x.c.s.Resource.Name))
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
