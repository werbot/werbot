//go:build redteam

package redteam

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tcpv1 "github.com/werbot/werbot/gen/werbot/connector/tcp/v1"
	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// Bounds of red-team 12 (13 §1, §14).
const (
	exportEvents  = 2000
	exportWorkers = 4 // one resource each: the updates never wait on one row
	// hookDelay holds every delivery at the receiver, so the export is still
	// running when the servers are killed.
	hookDelay = 5 * time.Second
	// exportResume bounds the delivery of the rest after the kill: the
	// export job of a killed replica stays running until River rescues it
	// (jobs.RescueStuckJobsAfter, docs/audit-export.md), then a batch per hookDelay.
	exportResume = jobs.RescueStuckJobsAfter + 2*time.Minute
	lagBound     = 30 // werbot_audit_sink_lag_seconds once the sink delivers again
	lagWithin    = time.Minute
)

// TestRedteam12ServerKilledDuringExport (13 §1, §14): SIGKILL of both
// server replicas while a webhook sink exports loses no event: every audit
// event of the organization since the sink exists reaches the receiver
// (repeats allowed), first seen in (xid, id) order; the events of the
// batch the kill interrupted arrive again; the cursor reaches the last one
// and the lag metric recovers.
func TestRedteam12ServerKilledDuringExport(t *testing.T) {
	phase3(t)
	rcv := p3stand.StartReceiver(t, cluster.CertDir, hookDelay)
	sink := webhookSink(t, rcv)
	ids := make([]uuid.UUID, exportWorkers)
	for i := range ids {
		ids[i] = st.AddPortResource(t, "rt-export-"+strconv.Itoa(i), &tcpv1.Config{Host: "echo", Ports: []*connectorv1.PortRange{{Port: 7}}})
	}
	t.Cleanup(func() { st.Healthy(t) }) // first of the cleanups: the deletions need the API
	from := dbNow(t)
	updateLabels(t, ids, exportEvents)
	want := auditEvents(t, from, dbNow(t))
	require.GreaterOrEqual(t, len(want), exportEvents, "one audit event per update")

	require.True(t, within(time.Minute, func() bool { return len(rcv.UIDs()) > 0 }), "the first delivery arrives")
	require.Less(t, len(firstSeen(want, rcv.UIDs())), len(want), "the export is still running at the kill")
	_, err := st.Compose(context.Background(), "kill", "-s", "SIGKILL", "server1", "server2")
	require.NoError(t, err)
	// events that arrived but stay past the committed cursor: the batch the kill interrupted
	resent := arrivedPastCursor(t, sink, rcv.UIDs())
	t.Logf("%d events arrived in a batch the kill interrupted", len(resent))
	st.Healthy(t)

	delivered := within(exportResume, func() bool { return len(firstSeen(want, rcv.UIDs())) == len(want) })
	require.True(t, delivered, "%d of %d events delivered within %s of the restart", len(firstSeen(want, rcv.UIDs())), len(want), exportResume)
	assert.Equal(t, want, firstSeen(want, rcv.UIDs()), "first seen in (xid, id) order")
	assert.True(t, caughtUp(t, sink, want[len(want)-1]), "the cursor is at or past the last event")
	assert.True(t, within(lagWithin, func() bool { return lagBelow(t, sink, lagBound) }), "lag below %d s", lagBound)
	assert.Zero(t, rcv.Rejected(), "every delivery is signed with the sink's secret")
	counts := map[uuid.UUID]int{}
	for _, id := range rcv.UIDs() {
		counts[id]++
	}
	again := 0
	for _, id := range resent {
		if counts[id] >= 2 {
			again++
		}
	}
	assert.Equal(t, len(resent), again, "every event of the interrupted batch is delivered again")
}

// arrivedPastCursor are the events of got the audit cursor of sink has not
// passed: delivered but not committed, so the export must send them again.
func arrivedPastCursor(t *testing.T, sink uuid.UUID, got []uuid.UUID) []uuid.UUID {
	t.Helper()
	rows, err := st.DB.Query(context.Background(), `SELECT DISTINCT e.id FROM audit_event e, audit_sink s
		WHERE s.id = $1 AND e.id = ANY($2) AND (e.xid, e.id) > (s.cursor_xid, s.cursor_id)`, sink, got)
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	return ids
}

// webhookSink creates an enabled OCSF webhook sink of the audit category to
// rcv with a new secret rcv checks; Cleanup deletes it (preflight 26: R16).
func webhookSink(t *testing.T, rcv *p3stand.Receiver) uuid.UUID {
	t.Helper()
	secret := export.NewWebhookSecret()
	rcv.SetSecret(secret)
	res, err := st.Edge.AuditSinks.Create(context.Background(), connect.NewRequest(&werbotv1.AuditSinkServiceCreateRequest{
		Sink: &werbotv1.AuditSink{Name: "rt-export", Kind: "webhook", Format: "ocsf", Categories: []string{"audit"}, Enabled: true,
			Config: &werbotv1.AuditSinkConfig{Url: rcv.URL, CaPem: rcv.CAPEM}},
		Secret: secret,
	}))
	require.NoError(t, err)
	id := res.Msg.GetSink().GetId()
	t.Cleanup(func() {
		_, err := st.Edge.AuditSinks.Delete(context.Background(), connect.NewRequest(&werbotv1.AuditSinkServiceDeleteRequest{Id: id}))
		assert.NoError(t, err, "delete sink")
	})
	return uuid.MustParse(id)
}

// updateLabels changes the labels of the resources ids n times in all,
// one worker per resource; every update writes one audit event.
func updateLabels(t *testing.T, ids []uuid.UUID, n int) {
	t.Helper()
	ctx := context.Background()
	var failed atomic.Int64
	var wg sync.WaitGroup
	for w, id := range ids {
		got, err := st.Edge.Resources.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: id.String()}))
		require.NoError(t, err)
		r := got.Msg.GetResource()
		wg.Go(func() {
			for i := w; i < n; i += len(ids) {
				if _, err := st.Edge.Resources.UpdateResource(ctx, connect.NewRequest(&werbotv1.UpdateResourceRequest{Id: r.GetId(),
					Name: r.GetName(), GatewayId: r.GetGatewayId(), Config: r.GetConfig(), Labels: map[string]string{"rt-export": strconv.Itoa(i)}})); err != nil {
					failed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	require.Zero(t, failed.Load(), "failed resource updates")
}

// auditEvents are the ids of the organization's audit events of the audit
// category (export.CategoryOf) created in [from, to), in (xid, id) order.
func auditEvents(t *testing.T, from, to time.Time) []uuid.UUID {
	t.Helper()
	rows, err := st.DB.Query(context.Background(), `SELECT id FROM audit_event WHERE org_id = $1 AND created_at >= $2 AND created_at < $3
		AND action NOT LIKE 'session.%' AND action NOT LIKE 'recording.%' ORDER BY xid, id`, st.OrgID, from, to)
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	return ids
}

// firstSeen are the ids of want in the order of their first occurrence in got.
func firstSeen(want, got []uuid.UUID) []uuid.UUID {
	in, seen := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for _, id := range want {
		in[id] = true
	}
	var out []uuid.UUID
	for _, id := range got {
		if in[id] && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// caughtUp reports whether the audit cursor of sink is at or past event.
func caughtUp(t *testing.T, sink, event uuid.UUID) bool {
	t.Helper()
	var ok bool
	require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT (s.cursor_xid, s.cursor_id) >= (e.xid, e.id)
		FROM audit_sink s, audit_event e WHERE s.id = $1 AND e.id = $2`, sink, event).Scan(&ok))
	return ok
}

// lagBelow reports whether some server replica exports the lag of sink and
// every replica that does reports less than bound seconds.
func lagBelow(t *testing.T, sink uuid.UUID, bound int64) bool {
	t.Helper()
	seen := false
	for _, svc := range []string{"server1", "server2"} {
		v, err := cluster.ReadMetric(st.Addr(t, svc, 9100), "werbot_audit_sink_lag_seconds", "sink", sink.String())
		switch {
		case errors.Is(err, cluster.ErrNoSeries):
			continue // only the replica that ran the schedule exports it
		case err != nil || v >= bound:
			return false
		}
		seen = true
	}
	return seen
}
