package httpproxy

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"time"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

const errTruncated = "truncated"

// initLog sets up the querylog of the proxy: its Guard, or, for a session
// that has a recording and no Guard, a log-only one (it checks nothing,
// writes one line per request and masks the session's credential values in
// them).
func (p *Proxy) initLog(s *gateway.Session) {
	p.guard, p.t0 = p.cfg.Guard, time.Now()
	p.secrets = newSecretSet(p.cfg)
	if p.guard != nil || s.Recording == nil {
		return
	}
	hooks := gateway.SessionHooks{}
	if len(p.secrets.long) > 0 {
		hooks.Redact = p.secrets.text
	}
	p.guard = dbproxy.NewGuard(s, hooks, dbproxy.GuardConfig{Type: s.Resource.Type, Metrics: s.Metrics})
}

// bodyTap counts the request body and keeps its first max bytes.
type bodyTap struct {
	io.ReadCloser
	n   int64
	max int
	buf []byte
}

func (t *bodyTap) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if room := t.max - len(t.buf); room > 0 && n > 0 {
		t.buf = append(t.buf, p[:min(n, room)]...)
	}
	t.n += int64(n)
	return n, err
}

// countWriter records the status and the body bytes of the answer. It
// leaves flushing and hijacking to http.ResponseController through Unwrap.
type countWriter struct {
	http.ResponseWriter
	status int
	n      int64
}

func (w *countWriter) WriteHeader(code int) {
	if code >= 200 || code == http.StatusSwitchingProtocols {
		w.status = code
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
// before its end and the client is still there.
type watchBody struct {
	io.ReadCloser
	ctx context.Context
	in  *inbound
}

func (b *watchBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.ctx.Err() == nil {
		b.in.err = errTruncated
	}
	return n, err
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
	rl := &requestLog{start: time.Now(), w: &countWriter{ResponseWriter: w}}
	if r.Body != nil && r.Body != http.NoBody {
		keep := 0
		if p.cfg.LogBodies {
			keep = MaxLogBody + 1 + p.secrets.longest
		}
		rl.tap = &bodyTap{ReadCloser: r.Body, max: keep}
		r = r.Clone(r.Context())
		r.Body = rl.tap
	}
	return rl.w, r, func() { p.logRequest(r, in, rl) }
}

func (p *Proxy) logRequest(r *http.Request, in *inbound, rl *requestLog) {
	// credential values are masked before any cut, so none is left half at one
	path := p.secrets.text(cmp.Or(in.path, r.URL.EscapedPath()))
	e := dbproxy.JournalEntry("request", dbproxy.Op{Text: r.Method + " " + path}, dbproxy.Verdict{}, rl.start.Sub(p.t0))
	e.Method, e.Path = r.Method, dbproxy.LogText(path)
	e.Host, e.Query = dbproxy.LogText(p.secrets.text(r.Host)), dbproxy.LogText(p.secrets.text(maskQuery(r.URL.RawQuery)))
	e.Status, e.RespBytes, e.Error = cmp.Or(rl.w.status, http.StatusOK), rl.w.n, in.err
	e.DurationUS = max(1, time.Since(rl.start).Microseconds())
	if in.err == errAmbiguousPath || refused(in.err) {
		e.Decision = "deny"
	}
	if in.frames != nil { // the upgrade ran; ReverseProxy hijacked the connection and wrote the 101 itself
		e.Status, e.FramesIn, e.FramesOut = http.StatusSwitchingProtocols, in.frames.in.n.Load(), in.frames.out.n.Load()
	}
	if rl.tap != nil {
		e.ReqBytes = rl.tap.n
		if p.cfg.LogBodies {
			e.Body = logBody(p.secrets, r.Header.Get("Content-Type"), rl.tap.buf)
		}
	}
	p.guard.Log(e)
}
