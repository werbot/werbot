package app

import (
	"context"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// waitFor polls cond every second until it holds; after within the test
// fails with what.
func waitFor(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(within); !cond(); time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, within)
		}
	}
}

// testSink sends the test event to sink and reports whether it was delivered.
func (a *auditStand) testSink(t *testing.T, sink string) *werbotv1.AuditSinkServiceTestResponse {
	t.Helper()
	res, err := a.sinkClient().Test(context.Background(), connect.NewRequest(&werbotv1.AuditSinkServiceTestRequest{Id: sink}))
	require.NoError(t, err)
	return res.Msg
}

// waitReady waits until every receiver of the stand accepts a test event:
// up --wait does not wait for the Collector to listen.
func (a *auditStand) waitReady(t *testing.T) {
	t.Helper()
	for _, id := range a.sinks {
		waitFor(t, 30*time.Second, "receiver of sink "+id+" ready", func() bool { return a.testSink(t, id).GetDelivered() })
	}
}

// waitDelivered waits until every id of ids reached all three sinks.
func (a *auditStand) waitDelivered(t *testing.T, ids []string, within time.Duration) {
	t.Helper()
	var got [3]bool
	waitFor(t, within, "every event at the OTLP, Collector syslog and rsyslog sinks", func() bool {
		got = a.delivered(t, ids)
		return got == [3]bool{true, true, true}
	})
}

// firstSeen are the ids of want in the order of their first occurrence in got.
func firstSeen(want, got []string) []string {
	in, seen := map[string]bool{}, map[string]bool{}
	for _, id := range want {
		in[id] = true
	}
	var out []string
	for _, id := range got {
		if in[id] && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// TestAuditExportCollectorAndSyslog: 2000 events reach the OTel Collector
// over OTLP and syslog (mTLS) and rsyslog (CEF) within 60 s, the OTLP ones
// first seen in (xid, id) order (spec D §1).
func TestAuditExportCollectorAndSyslog(t *testing.T) {
	a := startAuditStand(t)
	// Ruling T7-b: a syslog delivery ends when the receiver closes the session
	// after close_notify, not at the 15 s delivery timeout.
	for i, id := range a.sinks {
		start := time.Now()
		res := a.testSink(t, id)
		assert.True(t, res.GetDelivered(), "sink %d: %s", i, res.GetError())
		took := time.Since(start)
		t.Logf("sink %d: test delivery took %v", i, took)
		assert.Less(t, took, 3*time.Second, "sink %d", i)
	}

	ids := a.load(t, 2000)
	a.waitDelivered(t, ids, 60*time.Second)
	assert.Equal(t, ids, firstSeen(ids, otlpUIDs(t, a.received(t, "otelcol", "otlp.jsonl"))), "OTLP order is (xid, id)")
}

// sinkState is the cursors and failing_since of every sink.
func (a *auditStand) sinkState(t *testing.T) (cursors string, failing int) {
	t.Helper()
	require.NoError(t, a.pool.QueryRow(context.Background(), `SELECT
		string_agg(id || ' ' || cursor_xid || ' ' || cursor_id || ' ' || query_cursor_xid || ' ' || query_cursor_id, ',' ORDER BY id),
		count(*) FILTER (WHERE failing_since IS NOT NULL) FROM audit_sink`).Scan(&cursors, &failing))
	return cursors, failing
}

// exportJobs counts the audit.export jobs in state.
func (a *auditStand) exportJobs(t *testing.T, state string) int {
	t.Helper()
	var n int
	require.NoError(t, a.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM river_job WHERE kind = 'audit.export' AND state = $1::river_job_state", state).Scan(&n))
	return n
}

// caughtUp counts the sinks whose audit cursor reached the event id.
func (a *auditStand) caughtUp(t *testing.T, id string) int {
	t.Helper()
	var n int
	require.NoError(t, a.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_sink s
		WHERE (s.cursor_xid, s.cursor_id) >= (SELECT xid, id FROM audit_event WHERE id = $1::uuid)`, id).Scan(&n))
	return n
}

// TestAuditExportSurvivesServerRestart: events written while the receivers
// are down fail every sink and keep its cursor; server A stops while a
// delivery waits and leaves no job running (Ruling T11-c); server B on the
// same database delivers all of them within 120 s, every cursor reaches the
// last event and the sinks recover (spec D §1, Ruling R19).
func TestAuditExportSurvivesServerRestart(t *testing.T) {
	a := startAuditStand(t)
	require.NoError(t, a.compose(t, "pause", "otelcol", "rsyslog"))
	paused := true
	t.Cleanup(func() {
		if paused {
			_ = a.compose(t, "unpause", "otelcol", "rsyslog")
		}
	})

	before, _ := a.sinkState(t)
	ids := a.load(t, 1000)
	waitFor(t, 60*time.Second, "every sink failing", func() bool {
		_, failing := a.sinkState(t)
		return failing == len(a.sinks)
	})
	cursors, _ := a.sinkState(t)
	assert.Equal(t, before, cursors, "a failed delivery keeps the cursors")

	waitFor(t, 60*time.Second, "a delivery waiting for a paused receiver", func() bool { return a.exportJobs(t, "running") > 0 })
	start := time.Now()
	a.stop() // server A: its jobs are stopped with it, as in a process exit
	t.Logf("server A stopped in %v", time.Since(start))
	assert.Zero(t, a.exportJobs(t, "running"), "server A left no audit.export job running")
	require.NoError(t, a.compose(t, "unpause", "otelcol", "rsyslog"))
	paused = false
	a.serve(t) // server B
	a.waitDelivered(t, ids, 120*time.Second)
	waitFor(t, 30*time.Second, "every sink recovered", func() bool {
		_, failing := a.sinkState(t)
		return failing == 0 && a.caughtUp(t, ids[len(ids)-1]) == len(a.sinks)
	})
}

// delivered reports which of the three sinks have every id of ids.
func (a *auditStand) delivered(t *testing.T, ids []string) [3]bool {
	t.Helper()
	got := [3][]string{otlpUIDs(t, a.received(t, "otelcol", "otlp.jsonl")),
		syslogUIDs(t, a.received(t, "otelcol", "syslog.jsonl")), rsyslogUIDs(a.received(t, "rsyslog", "rsyslog.log"))}
	var ok [3]bool
	for i, uids := range got {
		ok[i] = len(missing(ids, uids)) == 0
	}
	return ok
}

// missing are the ids of want not in got.
func missing(want, got []string) []string {
	seen := make(map[string]bool, len(got))
	for _, id := range got {
		seen[id] = true
	}
	return slices.DeleteFunc(slices.Clone(want), func(id string) bool { return seen[id] })
}
