package gateway

import (
	"log/slog"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// siteDouble stands in for the gateway connector of the real "site" type in
// these pipeline tests (the real one imports this package): it has the same
// registration traits, checked on the real connector in
// siteconnector.TestSiteConnectorTraits: kinds http and stream, TargetDialer,
// HTTPConnector, FiltersOutput.
type siteDouble struct{ webConn }

func (siteDouble) Type() string   { return "site" }
func (siteDouble) Kinds() []Kind  { return []Kind{KindHTTP, KindStream} }
func (siteDouble) DialsTarget()   {}
func (siteDouble) FiltersOutput() {}

func init() { RegisterConnector(siteDouble{webConn{h: theWebHandler}}) }

// newSiteEnv is an http pipeline with the site resource "app", upstream http://192.0.2.10:80.
func newSiteEnv(t *testing.T) *httpEnv {
	t.Helper()
	e := newHTTPEnv(t)
	e.setSite(t, pipePolicies, "http://192.0.2.10:80")
	return e
}

// setSite makes "app" (type site) the app session's resource under policies.
func (e *httpEnv) setSite(t *testing.T, policies, upstream string) {
	t.Helper()
	e.m["rapp"] = uuid.New()
	pol := compileTest(t, e.m, policies, nil, res{"rapp", "app", "site"}, res{"rfake", "fake", "fake"})
	for i := range pol.resources {
		if pol.resources[i].Name == "app" {
			pol.resources[i].Config = []byte(`{"upstream":"` + upstream + `"}`)
		}
	}
	e.f.setPolicy(pol)
	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
		return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.m["rapp"]}, nil
	}
}

// A site under a PII rule opens with the session's output filter, whose failure
// ends the session pii_filter_failed; an http session of a type without the
// FiltersOutput marker stays refused before the server starts it.
func TestSiteOutputFilter(t *testing.T) {
	spy := &filterSpy{}
	e := newSiteEnv(t)
	e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
	e.p.cfg.Runtime.AddOutputFilter(spy.filter())

	s, err := e.p.Open(t.Context(), e.req("app")) // positive control: no rule applies
	require.NoError(t, err)
	assert.Nil(t, s.filter)
	e.p.abort(s)

	spy.tags()
	s, err = e.p.Open(t.Context(), e.req("app"))
	require.NoError(t, err)
	require.NotNil(t, s.filter)
	assert.Same(t, s.filter, e.p.hooks(s).Filter, "the connector gets it")
	_, done := e.run(t, s)
	require.Equal(t, http.StatusOK, getPath(s.HTTP.Handler, "/").Code)
	require.ErrorIs(t, s.filter.Fail(), ErrFilterFailed)
	<-done
	assert.Equal(t, []string{EndReasonFilterFailed}, e.waitEnds(t, s.ID))

	web := newHTTPEnv(t)
	web.p.cfg.Runtime = e.p.cfg.Runtime
	starts := web.ctl.startCalls
	_, err = web.p.Open(t.Context(), web.req("web"))
	require.ErrorIs(t, err, ErrFilterUnsupported)
	assert.Equal(t, starts, web.ctl.startCalls, "not started")
	requireDenials(t, web.p, "pii_unsupported")
}

// A session-gate rule on a site is refused: an http session cannot wait for
// a moderator.
func TestSiteGateRefused(t *testing.T) {
	e := newSiteEnv(t)
	g := &testGate{on: "app", admit: scripted(steps(doWait(waitLine)))}
	e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
	e.p.cfg.Runtime.AddGate(g.gate())
	_, err := e.p.Open(t.Context(), e.req("app"))
	require.ErrorIs(t, err, ErrGateDenied)
	assert.Equal(t, "gate_denied", e.onlyEnd(t).reason, "the started session ends gate_denied; nothing runs")
}

// With DenyLocalTargets a site whose upstream is a local address is refused
// before StartSession; another upstream passes.
func TestSiteDeniesLocalUpstreamEmbedded(t *testing.T) {
	e := newSiteEnv(t)
	e.p.guard = localGuard{deny: true}
	s, err := e.p.Open(t.Context(), e.req("app"))
	require.NoError(t, err, "positive control: a public upstream")
	e.p.abort(s)

	starts := e.ctl.startCalls
	for _, up := range []string{"http://127.0.0.1:8080", "http://[::1]:8080", "http://169.254.169.254:80"} {
		e.setSite(t, pipePolicies, up)
		_, err = e.p.Open(t.Context(), e.req("app"))
		require.ErrorIs(t, err, ErrTargetNotAllowed, up)
	}
	assert.Equal(t, starts, e.ctl.startCalls, "StartSession is not called")
	requireDenials(t, e.p, "target_not_allowed", "target_not_allowed", "target_not_allowed")

	e.p.guard = localGuard{} // a standalone gateway may reach a local upstream
	e.setSite(t, pipePolicies, "http://127.0.0.1:8080")
	s, err = e.p.Open(t.Context(), e.req("app"))
	require.NoError(t, err)
	e.p.abort(s)
}

// siteBaseline is the Cedar the server writes for agents on a site
// (internal/policy/compile_l3.go).
const siteBaseline = `
@id("agent:baseline:l3_connect")
permit (principal is Werbot::Agent, action in [Werbot::Action::"site.connect"], resource)
when { ["http", "stream", ""].contains(context.kind) };`

// An agent opens a site by the baseline of its type, no own permit needed;
// the exec baseline alone opens none.
func TestSiteAgentBaseline(t *testing.T) {
	agent := func(e *httpEnv) {
		e.f.with(func(f *fakeControl) {
			f.user = User{ID: e.m["u1"], Login: "alice", Agent: &Agent{ID: e.m["a1"], RunID: e.m["run1"], AuthAt: time.Now()}}
		})
	}
	open := func(t *testing.T, policies string) (*httpEnv, error) {
		e := newSiteEnv(t)
		e.m["a1"], e.m["run1"] = uuid.New(), uuid.New()
		s := testSnapshot(t, e.m, policies, nil, res{"rapp", "app", "site"})
		s.Resources[0].ConfigJson = []byte(`{"upstream":"http://192.0.2.10:80"}`)
		withAgents(t, s, e.m, testAgent{"a1", "u1", "active"})
		pol, err := CompilePolicy(s)
		require.NoError(t, err)
		e.f.setPolicy(pol)
		agent(e)
		e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
			return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.m["rapp"]}, nil
		}
		sess, err := e.p.Open(t.Context(), e.req("app"))
		if err == nil {
			e.p.abort(sess)
		}
		return e, err
	}
	baseline := pipePolicies + agentBaseline(nil, "site")
	e, err := open(t, baseline)
	require.ErrorIs(t, err, ErrDenied, "the exec baseline permits an agent exec only")
	assert.Zero(t, e.ctl.startCalls)

	_, err = open(t, baseline+siteBaseline)
	require.NoError(t, err, "the site baseline opens the session")
}
