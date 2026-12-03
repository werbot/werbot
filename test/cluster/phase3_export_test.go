//go:build cluster

package cluster

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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
	"github.com/werbot/werbot/test/internal/p3stand"
)

// Bounds of multi-node 22 (13 §14).
const (
	exportEvents  = 2000
	exportWorkers = 4 // one resource each: the updates never wait on one row
	// sinkDelay holds every delivery at the receiver below
	// export.DeliveryTimeout: a batch commits, and its run holds the sink's
	// lock for that long, long enough to find and pause the holder.
	sinkDelay   = 10 * time.Second
	pausedFor   = time.Minute
	pauseGrace  = 2 * time.Second // a request the holder sent before the pause arrives within it
	batchEvents = 500             // events of one export batch (internal/audit/export batchSize)
	// exportJob is the timeout of an audit.export job (internal/audit/export/jobs.go):
	// the paused run may end there; the retry waits export.Backoff(1) and the schedule (5 s).
	exportJob = 2 * time.Minute
	// sinkLock is the advisory lock class of a sink's export (TryLockSink; preflight 26: G13).
	sinkLock = 1464156738
)

// TestScenario22SingleSinkExecutor (13 §14 multi-node 22): one sink has
// one executor on two replicas. While the replica that is delivering is
// paused mid-delivery, its database connection still holds the sink's lock
// and nothing else delivers; after it resumes, every event arrives, first
// seen in (xid, id) order, the cursor only moves forward and no two
// deliveries ever run at once. Two guards keep the executor single: River
// keeps one live audit.export job per sink (exportUniqueStates include
// running, internal/audit/export/jobs.go:30) and a run takes the sink's
// advisory lock (TryLockSink); during the pause the first one already
// keeps the other replica out, so the test proves the behaviour, not
// which guard gave it.
func TestScenario22SingleSinkExecutor(t *testing.T) {
	st.Healthy(t)
	ctx := context.Background()
	rcv := p3stand.StartReceiver(t, CertDir, sinkDelay)
	ids := make([]uuid.UUID, exportWorkers)
	for i := range ids {
		ids[i] = st.AddPortResource(t, "c22-export-"+strconv.Itoa(i), &tcpv1.Config{Host: "echo", Ports: []*connectorv1.PortRange{{Port: 7}}})
	}
	sink := pausedSink(t, rcv)
	t.Cleanup(func() { st.Healthy(t) }) // before the deletions: they need the API
	from := dbNow(t)
	st.UpdateLabels(t, ids, exportEvents)
	want := st.AuditEvents(t, from, dbNow(t))
	require.GreaterOrEqual(t, len(want), exportEvents, "one audit event per update")
	cur := &cursorWatch{sink: sink}
	cur.sample(t)
	enableSink(t, sink, rcv)

	holder := deliveringHolder(t, rcv, sink)
	_, err := st.Compose(ctx, "pause", holder)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = st.Compose(context.Background(), "unpause", holder) }) // fails only when it runs already
	require.Less(t, len(FirstSeen(want, rcv.UIDs())), len(want), "the export is still running at the pause")
	time.Sleep(pauseGrace)
	arrived := len(rcv.UIDs())
	for end := time.Now().Add(pausedFor); time.Now().Before(end); time.Sleep(time.Second) {
		cur.sample(t)
	}
	assert.Equal(t, arrived, len(rcv.UIDs()), "no delivery while the lock holder %s is paused", holder)
	assert.Equal(t, holder, lockHolder(t, sink), "the paused %s still holds the sink's lock", holder)
	_, err = st.Compose(ctx, "unpause", holder)
	require.NoError(t, err)

	last := want[len(want)-1]
	within := exportJob + export.Backoff(1) + 5*time.Second + time.Duration(len(want)/batchEvents+2)*sinkDelay
	delivered := poll(ctx, within, func(context.Context) error {
		cur.sample(t)
		if got := len(FirstSeen(want, rcv.UIDs())); got < len(want) {
			return fmt.Errorf("%d of %d events delivered", got, len(want))
		}
		if !st.CaughtUp(t, sink, last) {
			return errors.New("the cursor is not past the last event")
		}
		return nil
	})
	require.NoError(t, delivered, "every event delivered and committed after the unpause")
	assert.Equal(t, want, FirstSeen(want, rcv.UIDs()), "first seen in (xid, id) order")
	assert.Equal(t, 1, rcv.MaxInFlight(), "one delivery at a time")
	assert.Zero(t, rcv.Rejected(), "every delivery is signed with the sink's secret")
	assert.False(t, cur.back, "the cursor never moves back")
}

// pausedSink creates a disabled OCSF webhook sink of the audit category to
// rcv with a new secret rcv checks: its cursor starts now, and nothing is
// delivered until enableSink. Cleanup deletes it (preflight 26: R16).
func pausedSink(t *testing.T, rcv *p3stand.Receiver) uuid.UUID {
	t.Helper()
	secret := export.NewWebhookSecret()
	rcv.SetSecret(secret)
	res, err := st.Edge.AuditSinks.Create(context.Background(), connect.NewRequest(&werbotv1.AuditSinkServiceCreateRequest{
		Sink: sinkOf(rcv, false), Secret: secret}))
	require.NoError(t, err)
	id := res.Msg.GetSink().GetId()
	t.Cleanup(func() {
		_, err := st.Edge.AuditSinks.Delete(context.Background(), connect.NewRequest(&werbotv1.AuditSinkServiceDeleteRequest{Id: id}))
		assert.NoError(t, err, "delete sink")
	})
	return uuid.MustParse(id)
}

// enableSink enables sink id; the stored secret stays.
func enableSink(t *testing.T, id uuid.UUID, rcv *p3stand.Receiver) {
	t.Helper()
	s := sinkOf(rcv, true)
	s.Id = id.String()
	_, err := st.Edge.AuditSinks.Update(context.Background(), connect.NewRequest(&werbotv1.AuditSinkServiceUpdateRequest{Sink: s}))
	require.NoError(t, err)
}

// sinkOf is the sink of the scenario delivering to rcv.
func sinkOf(rcv *p3stand.Receiver, enabled bool) *werbotv1.AuditSink {
	return &werbotv1.AuditSink{Name: "c22-export", Kind: "webhook", Format: "ocsf", Categories: []string{"audit"}, Enabled: enabled,
		Config: &werbotv1.AuditSinkConfig{Url: rcv.URL, CaPem: rcv.CAPEM}}
}

// deliveringHolder waits for a batch to arrive at rcv and returns the
// server replica holding the lock of sink: the run that sent the batch
// holds it until the receiver answers, sinkDelay later.
func deliveringHolder(t *testing.T, rcv *p3stand.Receiver, sink uuid.UUID) string {
	t.Helper()
	var holder string
	n := len(rcv.UIDs())
	err := poll(context.Background(), exportJob, func(context.Context) error {
		if len(rcv.UIDs()) == n {
			return fmt.Errorf("no delivery since %d events", n)
		}
		if holder = lockHolder(t, sink); holder == "" {
			return fmt.Errorf("a batch arrived, no replica holds the lock of sink %s", sink)
		}
		return nil
	})
	require.NoError(t, err, "a delivery in progress")
	return holder
}

// lockHolder is the server replica whose database connection holds the
// export lock of sink, by its client address; "" when none does.
func lockHolder(t *testing.T, sink uuid.UUID) string {
	t.Helper()
	var addr string
	err := st.DB.QueryRow(context.Background(), `SELECT coalesce(host(a.client_addr), '') FROM pg_locks l
		JOIN pg_stat_activity a ON a.pid = l.pid WHERE l.locktype = 'advisory' AND l.classid::bigint = $1
		AND l.objid = hashtext($2::uuid::text)::oid AND l.objsubid = 2 AND l.granted`, sinkLock, sink).Scan(&addr)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	require.NoError(t, err)
	return map[string]string{IPServer1: "server1", IPServer2: "server2"}[addr]
}

// cursorWatch samples the audit cursor of a sink and remembers a step back.
type cursorWatch struct {
	sink uuid.UUID
	xid  string
	id   uuid.UUID
	back bool
}

// sample reads the cursor and compares it with the last sample.
func (w *cursorWatch) sample(t *testing.T) {
	t.Helper()
	var ahead bool
	prev := w.xid
	if prev == "" {
		prev = "0"
	}
	require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT cursor_xid::text, cursor_id,
		(cursor_xid, cursor_id) >= ($2::text::xid8, $3::uuid) FROM audit_sink WHERE id = $1`, w.sink, prev, w.id).
		Scan(&w.xid, &w.id, &ahead))
	w.back = w.back || !ahead
}
