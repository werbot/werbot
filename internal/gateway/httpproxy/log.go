package httpproxy

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// MaxLogBody bounds the request body a querylog line keeps.
const MaxLogBody = 64 << 10

const (
	masked       = "[masked]"
	maskedValue  = "***"
	errTruncated = "truncated"
)

// secretKey names the JSON and form keys whose values a logged body masks.
var secretKey = regexp.MustCompile(`(?i)password|secret|token|key`)

// initLog sets up the querylog of the proxy: its Guard, or, for a session
// that has a recording and no Guard, a log-only one (it checks nothing,
// writes one line per request and masks the session's credential values in
// them).
func (p *Proxy) initLog(s *gateway.Session) {
	p.guard, p.t0 = p.cfg.Guard, time.Now()
	values := secretValues(p.cfg)
	p.secrets = values
	for _, v := range values {
		p.longestSecret = max(p.longestSecret, len(v))
	}
	if p.guard != nil || s.Recording == nil {
		return
	}
	hooks := gateway.SessionHooks{}
	if len(values) > 0 {
		hooks.Redact = func(text string) string { return maskAll(text, values) }
	}
	p.guard = dbproxy.NewGuard(s, hooks, dbproxy.GuardConfig{Type: s.Resource.Type, Metrics: s.Metrics})
}

// secretValues are the credential values of the session's injection.
func secretValues(cfg Config) []string {
	var out []string
	for _, v := range cfg.Injection.Secret.Values() {
		if len(v) > 0 {
			out = append(out, string(v))
		}
	}
	return out
}

// maskAll replaces every value in s.
func maskAll(s string, values []string) string {
	for _, v := range values {
		s = strings.ReplaceAll(s, v, masked)
	}
	return s
}

// maskQuery keeps the keys of a raw query and replaces each non-empty
// value with "***"; a part without "=" is masked whole.
func maskQuery(raw string) string {
	if raw == "" {
		return ""
	}
	pairs := strings.Split(raw, "&")
	for i, p := range pairs {
		if k, v, ok := strings.Cut(p, "="); ok && v != "" {
			pairs[i] = k + "=" + maskedValue
		} else if !ok && p != "" { // a bare component is all value
			pairs[i] = maskedValue
		}
	}
	return strings.Join(pairs, "&")
}

// logBody is the request body b as a querylog line keeps it: JSON and form
// bodies with the values of secret-named keys masked, text as it is, all
// with the session's credential values masked; "" for any other type, for a
// JSON or form body past MaxLogBody or one that does not parse (it cannot be
// masked by key). Text past MaxLogBody is cut.
func logBody(cfg Config, contentType string, b []byte) string {
	mt, _, _ := mime.ParseMediaType(contentType)
	values := secretValues(cfg)
	switch {
	case mt == "application/json" || strings.HasSuffix(mt, "+json"):
		return jsonBody(b, values)
	case mt == "application/x-www-form-urlencoded":
		return formBody(b, values)
	case strings.HasPrefix(mt, "text/"):
		text := maskAll(string(b), values)
		if len(text) > MaxLogBody {
			return gateway.TruncateUTF8(text, MaxLogBody) + dbproxy.Truncated
		}
		return text
	}
	return ""
}

func jsonBody(b []byte, values []string) string {
	if len(b) > MaxLogBody || !json.Valid(b) {
		return ""
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return ""
	}
	out, err := json.Marshal(maskJSON(v, values))
	if err != nil {
		return ""
	}
	return string(out)
}

// maskJSON masks the values of secret-named keys and the credential values
// in every string of v.
func maskJSON(v any, values []string) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			if secretKey.MatchString(k) {
				t[k] = masked
			} else {
				t[k] = maskJSON(e, values)
			}
		}
	case []any:
		for i, e := range t {
			t[i] = maskJSON(e, values)
		}
	case string:
		return maskAll(t, values)
	}
	return v
}

func formBody(b []byte, values []string) string {
	if len(b) > MaxLogBody {
		return ""
	}
	form, err := url.ParseQuery(string(b))
	if err != nil {
		return ""
	}
	for k, vs := range form {
		for i := range vs {
			if secretKey.MatchString(k) {
				vs[i] = masked
			} else {
				vs[i] = maskAll(vs[i], values)
			}
		}
	}
	return form.Encode()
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
			keep = MaxLogBody + 1 + p.longestSecret
		}
		rl.tap = &bodyTap{ReadCloser: r.Body, max: keep}
		r = r.Clone(r.Context())
		r.Body = rl.tap
	}
	return rl.w, r, func() { p.logRequest(r, in, rl) }
}

func (p *Proxy) logRequest(r *http.Request, in *inbound, rl *requestLog) {
	// credential values are masked before any cut, so none is left half at one
	path := maskAll(cmp.Or(in.path, r.URL.EscapedPath()), p.secrets)
	e := dbproxy.JournalEntry("request", dbproxy.Op{Text: r.Method + " " + path}, dbproxy.Verdict{}, rl.start.Sub(p.t0))
	e.Method, e.Path = r.Method, dbproxy.LogText(path)
	e.Host, e.Query = dbproxy.LogText(maskAll(r.Host, p.secrets)), dbproxy.LogText(maskAll(maskQuery(r.URL.RawQuery), p.secrets))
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
			e.Body = logBody(p.cfg, r.Header.Get("Content-Type"), rl.tap.buf)
		}
	}
	p.guard.Log(e)
}
