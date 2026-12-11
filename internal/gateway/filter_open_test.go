package gateway

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// TestFilterNoneZeroCalls: without an output filter nothing is asked or
// allocated, the session has no filter and no restriction, and its output
// passes as it is.
func TestFilterNoneZeroCalls(t *testing.T) {
	withFilterConn(t)
	e := newPipeEnv(t, 10)
	e.m["rfq"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, pipePolicies, nil, res{"rfq", "fq", "filterq"}))
	r, typ := e.streamReq("fq"), connector.Type{RecordFormat: connector.RecordQuerylog}
	req := AccessRequest{User: User{Login: "alice"}, Resource: Resource{Name: "fq", Type: "filterq"}}
	for name, rt := range map[string]*Runtime{"no runtime": nil, "no filter": NewRuntime(e.reg, slog.New(slog.DiscardHandler))} {
		e.p.cfg.Runtime = rt
		assert.Zero(t, testing.AllocsPerRun(100, func() {
			if _, _, f, err := e.p.authorizeSession(t.Context(), nil, req, r, typ); f != nil || err != nil {
				t.Fatal("a filter applies")
			}
		}), name)
	}
	s, client, _ := e.runFiltered(t, "fq")
	assert.Nil(t, s.filter)
	assert.Equal(t, Restrictions{}, s.Restrictions)
	assert.Equal(t, "a "+testPAN+"\n", lineTrip(t, client, "a "+testPAN+"\n"), "byte for byte")
}

// TestFilterSessionNoSecret: a filter sees the session as a gate does —
// no secret, no id — within FilterSessionTimeout; one that does not
// answer in time refuses the session then.
func TestFilterSessionNoSecret(t *testing.T) {
	spy := &filterSpy{}
	e := newFilterEnv(t, spy)
	before := time.Now()
	s := e.open(t, "fake", KindTerminal)
	t.Cleanup(func() { e.p.abort(s) })
	require.Len(t, spy.seen, 1)
	got := spy.seen[0]
	assert.Equal(t, sdkgw.Secret{}, got.Secret)
	assert.Equal(t, uuid.Nil, got.ID)
	assert.Equal(t, []any{sdkgw.KindTerminal, "alice", "fake", "fake"}, []any{got.Kind, got.User.Login, got.Resource.Name, got.Resource.Type})
	deadline, ok := spy.ctxs[0].Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, before.Add(FilterSessionTimeout), deadline, time.Second)

	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release) // the filter ignores its ctx: it returns only now
		silent := &filterSpy{answer: func(context.Context) (sdk.SessionFilter, error) { <-release; return nil, nil }}
		var log bytes.Buffer
		p := &Pipeline{log: slog.New(slog.NewTextHandler(&log, nil))}
		start := time.Now()
		_, err := p.sessionFilters(t.Context(), []OutputFilter{silent.filter()}, sdkgw.Session{})
		require.ErrorIs(t, err, ErrFilterFailed)
		assert.Equal(t, FilterSessionTimeout, time.Since(start))
		assert.Contains(t, log.String(), "feature=pii_masking reason=timeout", "the log names the filter asked")
	})
}

// TestFilterUnsupportedKinds: under a rule a stream whose connector does
// not filter its output is refused before the server starts it; a
// connector with FiltersOutput, a terminal and an exec pass. A policy
// denial and a stage-36 restriction keep their own reasons.
func TestFilterUnsupportedKinds(t *testing.T) {
	spy := &filterSpy{}
	e := newFilterEnv(t, spy)
	s, err := e.p.Open(t.Context(), e.streamReq("querylog"))
	require.NoError(t, err)
	assert.Nil(t, s.filter, "positive control: no rule applies")
	e.p.abort(s)

	spy.tags()
	starts := e.startCalls()
	_, err = e.p.Open(t.Context(), e.streamReq("querylog"))
	require.ErrorIs(t, err, ErrFilterUnsupported)
	require.ErrorIs(t, err, ErrDenied)
	assert.Equal(t, "PII masking is not supported for querylogger stream sessions", openText(err, "querylog", KindStream, e.f.policy))
	assert.Equal(t, "denied", streamCloseReason(err))
	assert.Equal(t, starts, e.startCalls(), "not started")
	requireDenials(t, e.p, "pii_unsupported")

	for _, r := range []OpenRequest{e.streamReq("fq"), e.req("fake", KindTerminal), e.cmdReq("fake", KindExec, "ls")} {
		s, err := e.p.Open(t.Context(), r)
		require.NoError(t, err, "%s %s", r.Resource, r.Kind)
		assert.NotNil(t, s.filter, "%s %s", r.Resource, r.Kind)
		e.p.abort(s)
	}

	asked := spy.asked.Load()
	_, err = e.p.Open(t.Context(), e.streamReq("denied"))
	require.ErrorIs(t, err, ErrDenied)
	require.NotErrorIs(t, err, ErrFilterUnsupported)
	r := e.req("streamonly", KindStream)
	r.Target = "10.0.0.1:80"
	_, err = e.p.Open(t.Context(), r)
	require.ErrorIs(t, err, errNoPortForward)
	requireDenials(t, e.p, "denied", "restricted")
	assert.Equal(t, asked+1, spy.asked.Load(), "a policy denial asks no filter; the restricted stream asks it once")
}

// TestFilterUnsupportedForward: an SSH forward to a stream its connector
// cannot mask is rejected with the refusal's text.
func TestFilterUnsupportedForward(t *testing.T) {
	spy := &filterSpy{}
	spy.tags()
	e := newSSHEnvWith(t, Config{}, func(p *Pipeline) {
		p.cfg.Runtime = NewRuntime(p.cfg.Metrics, p.log)
		p.cfg.Runtime.AddOutputFilter(spy.filter())
	})
	e.m["rq"] = uuid.New()
	e.f.with(func(f *fakeControl) { f.policy = compileTest(t, e.m, sshPolicies, nil, res{"rq", "q", "querylogger"}) })
	_, err := e.client(t, "alice+q").Dial("tcp", "10.0.0.1:5432")
	var oce *gossh.OpenChannelError
	require.ErrorAs(t, err, &oce)
	assert.Equal(t, []any{gossh.Prohibited, "PII masking is not supported for querylogger stream sessions"}, []any{oce.Reason, oce.Message})
}

// TestFilterSetsRestrictions: a filtered session is restricted; a file
// transfer under a rule is refused as restricted.
func TestFilterSetsRestrictions(t *testing.T) {
	spy := &filterSpy{}
	e := newFilterEnv(t, spy)
	s := e.open(t, "fake", KindTerminal)
	assert.Equal(t, Restrictions{}, s.Restrictions, "positive control: no rule, no gate")
	e.p.abort(s)

	spy.tags()
	s = e.open(t, "fake", KindTerminal)
	assert.Equal(t, RestrictAll, s.Restrictions)
	e.p.abort(s)
	_, err := e.p.Open(t.Context(), e.cmdReq("fake", KindExec, "scp -t /tmp"))
	require.ErrorIs(t, err, errNoFileTransfer)
	requireDenials(t, e.p, "restricted")
}

// TestFilterWithGate: a gated, filtered session is restricted once, by the
// gate; both the gate and the filter run.
func TestFilterWithGate(t *testing.T) {
	spy := &filterSpy{}
	spy.tags()
	e := newFilterEnv(t, spy)
	g := &testGate{on: "*", admit: startFollow}
	e.p.cfg.Runtime.AddGate(g.gate())

	s, err := e.p.Open(t.Context(), e.streamReq("fq"))
	require.NoError(t, err)
	t.Cleanup(func() { e.p.abort(s) })
	assert.Equal(t, RestrictAll, s.Restrictions)
	assert.NotNil(t, s.filter)
	applied, admitted, _ := g.seen()
	assert.Equal(t, []int{1, 1}, []int{len(applied), len(admitted)})
	assert.Equal(t, int64(1), spy.asked.Load())

	_, err = e.p.Open(t.Context(), e.cmdReq("fake", KindExec, "scp -t /tmp"))
	require.ErrorIs(t, err, errNoFileTransfer)
	requireDenials(t, e.p, "restricted")
	assert.Equal(t, int64(1), spy.asked.Load(), "the gate's restriction refused it first")
}

// TestFilterSessionErrorDenies: an error or a panic of a filter's Session,
// or a client that leaves, refuses the session before the server starts
// it, without the module's text; a running session lives on.
func TestFilterSessionErrorDenies(t *testing.T) {
	spy := &filterSpy{}
	e := newFilterEnv(t, spy)
	running := e.open(t, "fake", KindTerminal)
	e.runBlocking(t, running)

	for name, answer := range map[string]func(context.Context) (sdk.SessionFilter, error){
		"error": func(context.Context) (sdk.SessionFilter, error) { return nil, errors.New("rules for " + testPAN) },
		"panic": func(context.Context) (sdk.SessionFilter, error) { panic("rules for " + testPAN) },
	} {
		spy.set(answer)
		starts := e.startCalls()
		_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
		require.ErrorIs(t, err, ErrFilterFailed, name)
		assert.NotContains(t, err.Error(), testPAN, name)
		assert.Equal(t, "PII filter failed", openText(err, "fake", KindTerminal, e.f.policy), name)
		assert.Equal(t, "denied", streamCloseReason(err), name)
		assert.Equal(t, starts, e.startCalls(), name)
		requireDenials(t, e.p, "pii_filter_failed")
	}
	assert.NotContains(t, e.log.String(), testPAN, "the log holds no module text")

	ctx, cancel := context.WithCancel(t.Context())
	left := make(chan error, 1)
	spy.set(func(fctx context.Context) (sdk.SessionFilter, error) {
		cancel()
		<-fctx.Done()
		left <- fctx.Err()
		return nil, fctx.Err()
	})
	starts, logged := e.startCalls(), strings.Count(e.log.String(), "output filter failed")
	_, err := e.p.Open(ctx, e.req("fake", KindTerminal))
	require.ErrorIs(t, err, context.Canceled, "a client that left is no filter failure")
	assert.NotErrorIs(t, err, ErrFilterFailed)
	require.ErrorIs(t, <-left, context.Canceled, "the filter's ctx ends with the client")
	assert.Equal(t, starts, e.startCalls())
	assert.Equal(t, logged, strings.Count(e.log.String(), "output filter failed"), "not logged as a filter failure")
	requireDenials(t, e.p, "denied")
	assert.True(t, e.inHeartbeat(running.ID), "the running session lives on")
}

// TestFilterDenialReasonsValid: the refusals and the end of a failed
// filter pass the wire rules.
func TestFilterDenialReasonsValid(t *testing.T) {
	spy := &filterSpy{}
	spy.tags()
	e := newFilterEnv(t, spy)
	_, err := e.p.Open(t.Context(), e.streamReq("querylog"))
	require.ErrorIs(t, err, ErrFilterUnsupported)
	spy.set(func(context.Context) (sdk.SessionFilter, error) { return nil, errors.New("down") })
	_, err = e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrFilterFailed)
	requireDenials(t, e.p, "pii_unsupported", "pii_filter_failed")
	require.NoError(t, protovalidate.Validate(&gatewayv1.EndSessionRequest{SessionId: uuid.NewString(), Reason: EndReasonFilterFailed}))
	require.Error(t, protovalidate.Validate(&gatewayv1.EndSessionRequest{SessionId: uuid.NewString(), Reason: "pii_unsupported"}),
		"control: a value outside the list")
}
