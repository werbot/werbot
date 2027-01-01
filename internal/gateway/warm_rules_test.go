package gateway

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/sdk"
)

// rulesEnv is a filter env on the resource fq (filterq, FiltersOutput)
// whose user u1 is the sponsor of agent a1 in run run1 when agent is set,
// else a person, and whose output filter is a module "pii" stand-in: it
// masks (tag "x") while the module's snapshot part is not empty, as its
// OnSnapshot callback read it. apply applies a snapshot with that part;
// duringAsk makes the next filter ask apply one after it read the rule, as
// a snapshot that lands while a session opens. The user can also open the site
// "app" (siteSessions).
func rulesEnv(t *testing.T, agent bool) (e *pipeEnv, apply, duringAsk func(part string)) {
	t.Helper()
	spy := &filterSpy{}
	e = newFilterEnv(t, spy)
	e.m["a1"], e.m["run1"], e.m["rx"], e.m["rapp"] = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	s := testSnapshot(t, e.m, execTestPolicies+agentBaseline(nil, "execy")+siteBaseline+`
@id("agent:stream")
permit (principal is Werbot::Agent, action == Werbot::Action::"filterq.connect", resource);`, nil,
		res{"rx", "x", "execy"}, res{"rfq", "fq", "filterq"}, res{"rapp", "app", "site"})
	s.Resources[2].ConfigJson = []byte(`{"upstream":"http://192.0.2.10:80"}`)
	withAgents(t, s, e.m, testAgent{"a1", "u1", "active"})
	pol, err := CompilePolicy(s)
	require.NoError(t, err)
	e.f.setPolicy(pol)
	if agent {
		e.f.with(func(f *fakeControl) { f.user.Agent = &Agent{ID: e.m["a1"], RunID: e.m["run1"], AuthAt: time.Now()} })
	}
	rt := e.p.cfg.Runtime
	var rule atomic.Value
	rule.Store("")
	rt.OnSnapshot("pii", func(context.Context) error { rule.Store(string(rt.SnapshotPart("pii"))); return nil })
	apply = func(part string) {
		snap := &gatewayv1.Snapshot{ModuleParts: map[string][]byte{"pii": []byte(part)}}
		e.p.snapshotApplied(snap)
		e.p.modulesApplied(snap)
	}
	var pending atomic.Pointer[string]
	spy.set(func(context.Context) (sdk.SessionFilter, error) {
		read := rule.Load()
		if part := pending.Swap(nil); part != nil {
			apply(*part)
		}
		if read == "" {
			return nil, nil
		}
		return &tagFilter{tag: "x"}, nil
	})
	return e, apply, func(part string) { pending.Store(&part) }
}

// endingConn is filterConn that ends when its session is ended, as a real
// connector does: the stream closes with ctx.
type endingConn struct{ filterConn }

func (c endingConn) Serve(ctx context.Context, s *Session) error {
	defer context.AfterFunc(ctx, func() { _ = s.Stream.Close() })()
	return c.filterConn.Serve(ctx, s)
}

// runEnding opens a stream session to fq and serves it with endingConn on
// a pipe; done closes when Run returned.
func (e *pipeEnv) runEnding(t *testing.T) (*Session, net.Conn, <-chan struct{}) {
	t.Helper()
	s, err := e.p.Open(t.Context(), e.streamReq("fq"))
	require.NoError(t, err)
	client, server := net.Pipe()
	s.Stream = server
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = e.p.Run(t.Context(), s, endingConn{})
		_ = server.Close()
	}()
	t.Cleanup(func() { _ = client.Close(); <-done })
	return s, client, done
}

// ended waits for the session that done belongs to and returns its end reasons.
func ended(t *testing.T, e *pipeEnv, id uuid.UUID, done <-chan struct{}) []string {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	var reasons []string
	require.Eventually(t, func() bool { reasons = e.f.endsOf(id); return len(reasons) > 0 }, 5*time.Second, 5*time.Millisecond)
	return reasons
}

// TestRulesChangeClosesAgentStream: a snapshot that changes a module part
// (a PII rule added) ends an agent's open stream session — a warm db_query
// or MCP session of a run — with access_revoked; the run's next call opens
// a new session that the new rule masks. The log names the cause.
func TestRulesChangeClosesAgentStream(t *testing.T) {
	e, apply, _ := rulesEnv(t, true)
	s, client, done := e.runEnding(t)
	require.Equal(t, "a\n", lineTrip(t, client, "a\n"), "positive control: no rule, no filter")

	apply("mask")
	require.Equal(t, []string{"access_revoked"}, ended(t, e, s.ID, done))
	require.Contains(t, e.log.String(), `reason="module rules changed"`, "the log tells it from a revoked access")

	_, client2, _ := e.runEnding(t)
	require.Equal(t, "bx\n", lineTrip(t, client2, "b\n"), "the next session runs on the new rule")
}

// TestRulesChangeWhileAgentStreamOpens: a snapshot that changes a module
// part while an agent's stream session opens (after its filter was asked,
// before the session is tracked) ends that session with access_revoked
// before it serves under the old rules.
func TestRulesChangeWhileAgentStreamOpens(t *testing.T) {
	e, _, duringAsk := rulesEnv(t, true)
	duringAsk("mask")
	s, _, done := e.runEnding(t)
	require.Equal(t, []string{"access_revoked"}, ended(t, e, s.ID, done))
}

// TestRulesChangeClosesAgentStreamBeforePolicy: an agent's open stream session
// ends before the Policy of a snapshot with other module parts is stored, so it
// serves no call that this Policy allows.
func TestRulesChangeClosesAgentStreamBeforePolicy(t *testing.T) {
	e, _, _ := rulesEnv(t, true)
	s, client, done := e.runEnding(t)
	require.Equal(t, "a\n", lineTrip(t, client, "a\n"), "positive control: it serves")
	e.p.snapshotApplied(&gatewayv1.Snapshot{ModuleParts: map[string][]byte{"pii": []byte("mask")}}) // the tunnel stores the Policy after it
	require.Equal(t, []string{"access_revoked"}, ended(t, e, s.ID, done))
}

// TestNewPartsWhileAgentStreamStarts: other module parts that arrive while the
// server starts an agent's stream session end it as soon as it is tracked,
// before their callbacks have run.
func TestNewPartsWhileAgentStreamStarts(t *testing.T) {
	e, _, _ := rulesEnv(t, true)
	e.f.onStart = func(context.Context) {
		e.p.snapshotApplied(&gatewayv1.Snapshot{ModuleParts: map[string][]byte{"pii": []byte("mask")}})
	}
	s, _, done := e.runEnding(t)
	require.Equal(t, []string{"access_revoked"}, ended(t, e, s.ID, done))
}

// TestAgentStreamOpenedOnNewRulesStays: an agent's session that waited for the
// callbacks of a snapshot runs on its rules, so that snapshot does not end it.
func TestAgentStreamOpenedOnNewRulesStays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, _ := rulesEnv(t, true)
		run := make(chan struct{})
		e.p.cfg.Runtime.OnSnapshot("slow", func(context.Context) error { <-run; return nil })
		snap := &gatewayv1.Snapshot{ModuleParts: map[string][]byte{"pii": []byte("mask")}}
		e.p.snapshotApplied(snap)
		go e.p.modulesApplied(snap)
		open := (&moduleRules{pipeEnv: e}).opening(t.Context(), e.streamReq("fq"))
		require.Empty(t, open)
		run <- struct{}{}
		o := <-open
		synctest.Wait()
		require.NoError(t, o.err)
		require.NoError(t, e.p.active.causeOf(o.s.ID))
		e.p.abort(o.s)
	})
}

// TestRulesUnchangedKeepAgentStream: a snapshot with the same module parts
// leaves an agent's stream session open.
func TestRulesUnchangedKeepAgentStream(t *testing.T) {
	e, apply, _ := rulesEnv(t, true)
	apply("mask")
	s, client, _ := e.runEnding(t)
	require.Equal(t, "ax\n", lineTrip(t, client, "a\n"), "positive control: masked")
	apply("mask")
	require.Equal(t, "bx\n", lineTrip(t, client, "b\n"), "the session lives on")
	require.Empty(t, e.f.endsOf(s.ID))
}

// TestRulesChangeKeepsPersonSession: a person's session keeps the rules it
// started with (pii.md): a changed part does not end it.
func TestRulesChangeKeepsPersonSession(t *testing.T) {
	e, apply, _ := rulesEnv(t, false)
	s, client, _ := e.runEnding(t)
	require.Equal(t, "a\n", lineTrip(t, client, "a\n"), "positive control: no rule, no filter")
	apply("mask")
	require.Equal(t, "b\n", lineTrip(t, client, "b\n"), "the session lives on, unfiltered")
	require.Empty(t, e.f.endsOf(s.ID))
}

// siteSessions is e as the https front sees it, for openHTTP.
func (e *pipeEnv) siteSessions() *httpEnv {
	h := &httpEnv{pipeEnv: e, ctl: &appCtl{fakeControl: e.f}, appID: uuid.New()}
	e.p.ctl = h.ctl
	return h
}

// TestRulesChangeClosesAgentHTTP: all requests of a run token to a site share
// one http session, so an agent's ends with access_revoked once a module rule
// is added, changed or removed, and the next one opens on the new rules. A
// person's keeps the rules it started with, as an agent's does under a snapshot
// with the same ones.
func TestRulesChangeClosesAgentHTTP(t *testing.T) {
	for _, tc := range []struct {
		name          string
		agent         bool
		before, after string // the module part
		ends          bool
	}{
		{"rule added", true, "", "mask", true},
		{"rule changed", true, "mask", "mask more", true},
		{"rule removed", true, "mask", "", true},
		{"same rules", true, "mask", "mask", false},
		{"person, rule added", false, "", "mask", false},
		{"person, rule removed", false, "mask", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env, apply, _ := rulesEnv(t, tc.agent)
				e := env.siteSessions()
				apply(tc.before)
				s := e.openHTTP(t, "app")
				require.Equal(t, tc.before != "", s.filter != nil, "the rules at the start")

				apply(tc.after)
				if !tc.ends {
					require.Empty(t, e.endedWith(s.ID))
					require.Equal(t, http.StatusOK, getPath(s.HTTP.Handler, "/").Code, "the session lives on")
					return
				}
				require.Equal(t, []string{"access_revoked"}, e.endedWith(s.ID))
				require.Equal(t, http.StatusServiceUnavailable, getPath(s.HTTP.Handler, "/").Code, "it serves no request")
				next := e.openHTTP(t, "app")
				require.Equal(t, tc.after != "", next.filter != nil, "the next session runs on the new rules")
				require.Empty(t, e.endedWith(next.ID))
			})
		})
	}
}

// TestRulesChangeWhileAgentHTTPOpens: as TestRulesChangeWhileAgentStreamOpens,
// for an http session.
func TestRulesChangeWhileAgentHTTPOpens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, _, duringAsk := rulesEnv(t, true)
		e := env.siteSessions()
		e.openHTTP(t, "app") // sets the app session; positive control
		duringAsk("mask")
		s, err := e.p.Open(t.Context(), e.req("app"))
		require.NoError(t, err)
		e.run(t, s)
		require.Equal(t, []string{"access_revoked"}, e.endedWith(s.ID))
	})
}

// TestRotationKeepsAgentStream: a snapshot whose rotation part changed leaves an
// agent's stream session open.
func TestRotationKeepsAgentStream(t *testing.T) {
	e, apply, _ := rulesEnv(t, true)
	apply("") // the first snapshot
	s, client, _ := e.runEnding(t)
	snap := &gatewayv1.Snapshot{ModuleParts: map[string][]byte{"pii": nil, "rotation": []byte("due")}}
	e.p.snapshotApplied(snap)
	e.p.modulesApplied(snap)
	require.Equal(t, "a\n", lineTrip(t, client, "a\n"), "the session lives on")
	require.Empty(t, e.f.endsOf(s.ID))
}

// TestDigestParts: the digest tells parts apart by every byte of a name or
// a part and by where a name ends; equal parts, in any map order, are equal.
func TestDigestParts(t *testing.T) {
	base := digestParts(map[string][]byte{"pii": []byte("mask"), "mod": []byte("on")})
	require.Equal(t, base, digestParts(map[string][]byte{"mod": []byte("on"), "pii": []byte("mask")}), "positive control: equal parts")
	require.Equal(t, base, digestParts(map[string][]byte{"pii": []byte("mask"), "mod": []byte("on"), "rotation": []byte("due")}), "the rotation part has no rules")
	for name, parts := range map[string]map[string][]byte{
		"a byte of a part": {"pii": []byte("mosk"), "mod": []byte("on")},
		"a part less":      {"pii": []byte("mask")},
		"a name":           {"pij": []byte("mask"), "mod": []byte("on")},
		"a name boundary":  {"pi": []byte("imask"), "mod": []byte("on")},
	} {
		require.NotEqual(t, base, digestParts(parts), name)
	}
}
