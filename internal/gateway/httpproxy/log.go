package httpproxy

import (
	"cmp"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

const errTruncated = "truncated"

// opaqueClasses are the classes of a request without an operation text.
var opaqueClasses = []string{string(shellclass.Opaque)}

// bodyTap counts the request body and keeps its first max bytes. The
// transport may still read it when the answer is done.
type bodyTap struct {
	io.ReadCloser
	max int
	mu  sync.Mutex // guards n and buf
	n   int64
	buf []byte
}

func (t *bodyTap) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	t.mu.Lock()
	defer t.mu.Unlock()
	if room := t.max - len(t.buf); room > 0 && n > 0 {
		t.buf = append(t.buf, p[:min(n, room)]...)
	}
	t.n += int64(n)
	return n, err
}

// seen is the bytes read so far and the first of them.
func (t *bodyTap) seen() (n int64, head []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.n, t.buf
}

// countWriter records the status and the body bytes of the answer to in. It
// leaves flushing and hijacking to http.ResponseController through Unwrap.
type countWriter struct {
	http.ResponseWriter
	in     *inbound
	status int
	n      int64
}

func (w *countWriter) WriteHeader(code int) {
	if code >= 200 || code == http.StatusSwitchingProtocols {
		w.status = code
	}
	if code < 200 { // a 1xx answer is the application's, over HTTP/2 a 101 too, and ReverseProxy passes it on without modifyResponse
		w.in.hidden.headers(w.Header())
		dropMark(w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *countWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.n += int64(n)
	return n, err
}

func (w *countWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// watchBody marks the request truncated when the upstream's body breaks
// before its end and the client is still there, or with why a streamed answer
// ends at a part that is not passed on. Close masks the trailers as
// the headers are and drops the mark from them: they are complete then, and
// ReverseProxy copies them after it.
type watchBody struct {
	io.ReadCloser
	resp *http.Response
	in   *inbound
}

func (b *watchBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == nil || err == io.EOF {
		return n, err
	}
	if refused, ok := errors.AsType[refusedAnswer](err); ok {
		b.in.err = b.in.hidden.text(refused.Error())
	} else if b.resp.Request.Context().Err() == nil {
		b.in.err = errTruncated
	}
	return n, err
}

func (b *watchBody) Close() error {
	err := b.ReadCloser.Close()
	b.in.hidden.headers(b.resp.Trailer)
	dropMark(b.resp.Trailer)
	return err
}

// requestLog is what one request leaves for its querylog line.
type requestLog struct {
	start time.Time
	w     *countWriter
	tap   *bodyTap // nil without a request body to log
}

// logged wraps w and r.Body to count the request; the returned func writes
// its querylog line and runs when the answer is done.
func (p *Proxy) logged(w http.ResponseWriter, r *http.Request, in *inbound) (http.ResponseWriter, *http.Request, func()) {
	rl := &requestLog{start: time.Now(), w: &countWriter{ResponseWriter: w, in: in}}
	if r.Body != nil && r.Body != http.NoBody {
		keep := 0
		if p.cfg.LogBodies {
			keep = MaxLogBody + 1 + p.secrets.longest
		}
		rl.tap = &bodyTap{ReadCloser: r.Body, max: keep}
		r = r.Clone(r.Context())
		r.Body = rl.tap
		r.Body = httpserver.WholeBody(r)
	}
	return rl.w, r, func() { p.logRequest(r, in, rl) }
}

func (p *Proxy) logRequest(r *http.Request, in *inbound, rl *requestLog) {
	// credential values are masked before any cut, so none is left half at one
	path := p.secrets.text(cmp.Or(in.path, r.URL.EscapedPath(), r.URL.Opaque))
	e := dbproxy.JournalEntry("request", dbproxy.Op{Text: r.Method + " " + path}, in.verdict, rl.start.Sub(p.t0))
	if e.Full = p.operationText(r, in); e.Full == "" {
		e.Classes = opaqueClasses
	}
	e.Method, e.Path = r.Method, dbproxy.LogText(path)
	e.Host, e.Query = dbproxy.LogText(p.secrets.text(r.Host)), dbproxy.LogText(p.secrets.text(maskQuery(r.URL.RawQuery)))
	e.Status, e.RespBytes, e.Error = cmp.Or(rl.w.status, http.StatusOK), rl.w.n, in.err
	e.DurationUS = max(1, time.Since(rl.start).Microseconds())
	if in.approved {
		e.Approval = in.verdict.ApprovalID
	}
	if in.denied {
		e.Decision = "deny"
	}
	if in.frames != nil { // the upgrade ran; ReverseProxy hijacked the connection and wrote the 101 itself
		e.Status, e.FramesIn, e.FramesOut = http.StatusSwitchingProtocols, in.frames.in.n.Load(), in.frames.out.n.Load()
	}
	if rl.tap != nil {
		n, head := rl.tap.seen()
		e.ReqBytes = n
		if p.cfg.LogBodies {
			e.Body = logBody(p.secrets, p.cfg.MaskJSON, r.Header.Get("Content-Type"), head)
		}
	}
	if p.cfg.Annotate != nil {
		e = p.annotated(r, e)
	}
	p.guard.Log(e)
}

// annotated is e as Annotate leaves it; its own function, so the line of a proxy
// without Annotate does not move to the heap for it.
func (p *Proxy) annotated(r *http.Request, e dbproxy.Entry) dbproxy.Entry {
	p.cfg.Annotate(r, &e)
	return e
}

// operationText is the text the writer classifies the line of r by: the
// checked one, else the text of the request as it came; "" for a target
// without one canonical path. It never enters the line.
func (p *Proxy) operationText(r *http.Request, in *inbound) string {
	if in.text != "" {
		return in.text
	}
	path, ok := CanonicalPath(r.URL.EscapedPath())
	if !ok || pathless(r) {
		return ""
	}
	return sitequery.Text(p.request(r, path))
}
