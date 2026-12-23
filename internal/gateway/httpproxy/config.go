package httpproxy

import (
	"crypto/tls"
	"net/http"
	"net/url"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// Config configures the proxy of one session.
type Config struct {
	Upstream  *url.URL    // from site.Upstream: https, http or h2c, with an explicit port
	TLS       *tls.Config // of an https upstream (UpstreamTLS); nil: verified against the system roots
	Injection Injection
	// Transport carries the requests in place of a transport of the proxy: it
	// must connect through the session's Dial itself, set Response.Request as
	// http.Transport does, and it is the caller's to close. TLS is not used then.
	Transport http.RoundTripper
	// Unavailable answers a request the upstream did not answer, in place of the
	// text and the status 502 of the proxy. err may name the upstream's address: it
	// is not for the client. It also sets gateway.AnswerMark. nil: the proxy answers.
	// An answer that broke off before anything of it was passed on is ErrBrokeOff.
	Unavailable func(w http.ResponseWriter, err error)
	// Refused answers a request whose answer the masking or the output filter does
	// not pass on, in place of the ErrorBody and the status 502 of the proxy. The
	// text of err says why and is for the client. It also sets gateway.AnswerMark.
	// nil: the proxy answers.
	Refused func(w http.ResponseWriter, err error)
	// JWT sets JWTHeader ("" is AssertionHeader) to the value of Assertion on
	// every request, in Authorization as a bearer token; an Assertion error
	// answers 503 without calling the upstream.
	JWT       bool
	JWTHeader string
	Assertion func() (string, error)
	// SetHeaders are set on every request, in place of a header of the same name
	// that the credential sets. StripExtra must name each: the client may send
	// another spelling.
	SetHeaders http.Header
	// PassAuthorization lets the client's Authorization through, except a
	// local port token; an injected credential replaces it.
	PassAuthorization bool
	StripExtra        []string // headers stripped besides DefaultStrip
	// Guard checks every request before the upstream is called and writes its
	// querylog line; New refuses a session without one. A request it checks needs a
	// path with one reading, and the upstream gets that canonical path. While no
	// rule applies to the session (Guard.Free) the path passes as sent, unless
	// Upstream has a path other than "/": then it is canonical too, so a
	// request never leaves that path. A target that is no path is refused in
	// every session. Close closes the Guard.
	Guard *dbproxy.Guard
	// Hooks are the hooks the Guard was built with: with Limits the session is
	// an agent's, whose request does not wait for an approval.
	Hooks gateway.SessionHooks
	// BodyField is the JSON body field a rule needs to classify a request of
	// method and canonical path, "" for none; nil reads no body for the rules.
	BodyField func(method, path string) string
	// MaskJSON are the paths of the secret JSON fields of the application
	// (mask_json of its preset): an agent gets them masked, whatever its
	// policy, and so does the querylog of any session with LogBodies.
	MaskJSON []string
	// LogBodies puts the request body in its querylog line (JSON and form
	// keys named password, secret, token or key and the session's credential
	// values masked, and the fields of MaskJSON; at most MaxLogBody).
	LogBodies bool
	// Annotate may change the querylog line of a request before it is written: it
	// runs once per request, when its answer is done, on the goroutine that serves
	// r. nil: the line is written as it is.
	Annotate func(r *http.Request, e *dbproxy.Entry)
	// Stream says how an answer passes the masking and the output filter; it is
	// asked before the body is read, and only in a session that has one of them:
	// without them every answer streams as it is. An answer of a type the mode does
	// not read is refused, so an error answer of another type needs StreamNone.
	// nil: every answer is held whole.
	Stream func(*http.Response) StreamMode
	// AllowWebSocket lets a WebSocket upgrade through (site allow_websocket);
	// without it the upgrade is refused before the upstream is called.
	AllowWebSocket bool
	// Budget is charged for every request that goes out; one past it is
	// answered 429 without calling the upstream. nil: no budget.
	Budget *Limiter
}
