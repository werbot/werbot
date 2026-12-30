package httpproxy

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

type rule func(gateway.AccessRequest) gateway.Decision

// policy is a fake PDP: without a rule no rule applies to the session.
type policy struct {
	mu      sync.Mutex
	version int
	rule    rule
	got     []gateway.AccessRequest
}

func (p *policy) Decide(r gateway.AccessRequest) gateway.Decision {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, r)
	if p.rule == nil {
		return gateway.Decision{Allow: true}
	}
	return p.rule(r)
}

func (p *policy) Version() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strconv.Itoa(p.version)
}

func (p *policy) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	p.mu.Lock()
	defer p.mu.Unlock()
	return gateway.QueryProfile{Rules: p.rule != nil}
}

// set is a new snapshot with rule r.
func (p *policy) set(r rule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.version, p.rule = p.version+1, r
}

func (p *policy) decided() []gateway.AccessRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]gateway.AccessRequest(nil), p.got...)
}

func allowAll(gateway.AccessRequest) gateway.Decision {
	return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
}

// denyClass denies class with message no.
func denyClass(class string) rule {
	return func(r gateway.AccessRequest) gateway.Decision {
		if r.Classes[0] == class {
			return gateway.Decision{Message: "no", Reasons: []string{"rule:deny"}}
		}
		return allowAll(r)
	}
}

// askFor asks for an approval of class.
func askFor(class string) rule {
	return func(r gateway.AccessRequest) gateway.Decision {
		if r.Classes[0] == class && !r.ApprovalGranted {
			return gateway.Decision{Obligations: []string{gateway.ObligationApproval}, Reasons: []string{"rule:ask"}}
		}
		return allowAll(r)
	}
}

// agent are the limits that make a session an agent's.
var agent = &gateway.AgentLimits{MaxQueries: 1000}

// l3Proxy is a proxy to u as siteconnector builds it for a resource with
// preset, its session checked by pdp.
func l3Proxy(t testing.TB, u *upstream, preset string, pdp gateway.PDP, h gateway.SessionHooks, cfg Config) (*Proxy, *connectortest.MemRecording) {
	t.Helper()
	rec := &connectortest.MemRecording{}
	s, _ := session(u.srv)
	s.Recording = rec
	h.PDP = pdp
	c, ok := sitequery.ForPreset(preset)
	require.True(t, ok)
	cfg.Hooks, cfg.BodyField = h, c.BodyField
	cfg.Guard = siteGuard(s, h, preset)
	if cfg.Upstream == nil {
		cfg.Upstream = plainUpstream()
	}
	p, err := New(s, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return p, rec
}

// siteGuard is the Guard of a site session with the rules of preset; a
// session without a recording gets one that keeps nothing.
func siteGuard(s *gateway.Session, h gateway.SessionHooks, preset string) *dbproxy.Guard {
	if s.Recording == nil {
		s.Recording = gateway.NopRecording(uuid.Nil, 0, 0, "")
	}
	c, _ := sitequery.ForPreset(preset)
	return dbproxy.NewGuard(s, h, dbproxy.GuardConfig{Type: "site", Cache: "site:" + preset, Dialect: c})
}

// freeGuard is the Guard of a session no rule applies to.
func freeGuard(t testing.TB, s *gateway.Session) *dbproxy.Guard {
	t.Helper()
	g := siteGuard(s, gateway.SessionHooks{}, "")
	t.Cleanup(g.Close) // a proxy that was not built does not close it
	return g
}

// send writes the raw HTTP/1.1 request to srv and returns the status and body
// of the answer.
func send(t *testing.T, srv *httptest.Server, raw string) (status int, body string) {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	_, err = io.WriteString(c, raw)
	require.NoError(t, err)
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // test connection
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(b)
}

// refusalOf is the JSON answer w, whose status and headers it checks.
func refusalOf(t *testing.T, w *httptest.ResponseRecorder, status int) ErrorBody {
	t.Helper()
	require.Equal(t, status, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var b ErrorBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &b))
	return b
}

func request(method, path string) *http.Request {
	return httptest.NewRequest(method, frontURL+path, nil)
}
