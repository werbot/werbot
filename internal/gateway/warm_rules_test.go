package gateway

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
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
// a snapshot that lands while a session opens.
func rulesEnv(t *testing.T, agent bool) (e *pipeEnv, apply, duringAsk func(part string)) {
	t.Helper()
	spy := &filterSpy{}
	e = newFilterEnv(t, spy)
	e.m["a1"], e.m["run1"], e.m["rx"] = uuid.New(), uuid.New(), uuid.New()
	s := testSnapshot(t, e.m, execTestPolicies+agentBaseline(nil, "execy")+`
@id("agent:stream")
permit (principal is Werbot::Agent, action == Werbot::Action::"filterq.connect", resource);`, nil,
		res{"rx", "x", "execy"}, res{"rfq", "fq", "filterq"})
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

// TestDigestParts: the digest tells parts apart by every byte of a name or
// a part and by where a name ends; equal parts, in any map order, are equal.
func TestDigestParts(t *testing.T) {
	base := digestParts(map[string][]byte{"pii": []byte("mask"), "mod": []byte("on")})
	require.Equal(t, base, digestParts(map[string][]byte{"mod": []byte("on"), "pii": []byte("mask")}), "positive control: equal parts")
	for name, parts := range map[string]map[string][]byte{
		"a byte of a part": {"pii": []byte("mosk"), "mod": []byte("on")},
		"a part less":      {"pii": []byte("mask")},
		"a name":           {"pij": []byte("mask"), "mod": []byte("on")},
		"a name boundary":  {"pi": []byte("imask"), "mod": []byte("on")},
	} {
		require.NotEqual(t, base, digestParts(parts), name)
	}
}
