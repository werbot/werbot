//go:build load

package load

import (
	"context"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/internal/p3stand"
)

const (
	eventTx    = 1000 // audit events per inserting transaction
	exportPoll = 100 * time.Millisecond
	exportJob  = 2 * time.Minute // an audit.export job's timeout: the first run starts within it
)

// l6ExportThroughput: *l6Events audit events (resource.update of target)
// wait behind a disabled OCSF webhook sink; once it is enabled, every one
// reaches the receiver of this process, which answers at once, at
// exportRate events a second or more from the first delivery to the last.
// Server RSS stays within budget in every sample.
func l6ExportThroughput(t *testing.T) {
	target := st.SetupPhase3(t).Resources["prod-db"]
	rcv := p3stand.StartReceiver(t, cluster.CertDir, 0)
	sink := exportSink(t, rcv)
	want := insertEvents(t, *l6Events, target)
	ctx, stop := context.WithCancel(t.Context())
	samples := sampleEvery(ctx, t, st)
	sink.Enabled = true
	_, err := st.Edge.AuditSinks.Update(t.Context(), connect.NewRequest(&werbotv1.AuditSinkServiceUpdateRequest{Sink: sink}))
	require.NoError(t, err, "enable the sink")

	d := newDeliveries(want)
	deadline := time.Now().Add(exportJob + time.Duration(len(want)/exportRate)*time.Second)
	for d.left() > 0 && time.Now().Before(deadline) {
		time.Sleep(exportPoll)
		d.add(rcv.UIDsFrom(d.seen), time.Now()) // only the new ones: the poll never copies the whole list
	}
	stop()
	all := <-samples
	report(t, "L6", "export: events delivered", fmt.Sprint(len(want)), fmt.Sprintf("%d of %d", len(want)-d.left(), len(want)), d.left() == 0)
	report(t, "L6", "export rate (one sink)", fmt.Sprintf("≥ %d events/s", exportRate), fmt.Sprintf("%.0f events/s", d.rate()),
		d.left() == 0 && d.rate() >= exportRate)
	assert.Zero(t, rcv.Rejected(), "every delivery is signed with the sink's secret")
	reportRSS(t, "L6", all, "server1", serverBudget)
	reportRSS(t, "L6", all, "server2", serverBudget)
}

// exportSink creates a disabled OCSF webhook sink of the audit category to
// rcv with a secret rcv checks: its cursor starts now. Cleanup deletes it
// (preflight 26: R16).
func exportSink(t *testing.T, rcv *p3stand.Receiver) *werbotv1.AuditSink {
	t.Helper()
	secret := export.NewWebhookSecret()
	rcv.SetSecret(secret)
	s := &werbotv1.AuditSink{Name: "l6-export", Kind: "webhook", Format: "ocsf", Categories: []string{"audit"},
		Config: &werbotv1.AuditSinkConfig{Url: rcv.URL, CaPem: rcv.CAPEM}}
	res, err := st.Edge.AuditSinks.Create(t.Context(), connect.NewRequest(&werbotv1.AuditSinkServiceCreateRequest{Sink: s, Secret: secret}))
	require.NoError(t, err, "create the sink")
	s.Id = res.Msg.GetSink().GetId()
	t.Cleanup(func() {
		_, err := st.Edge.AuditSinks.Delete(context.Background(), connect.NewRequest(&werbotv1.AuditSinkServiceDeleteRequest{Id: s.Id}))
		assert.NoError(t, err, "delete the sink")
	})
	return s
}

// insertEvents inserts n audit events of alice updating resource target,
// eventTx a transaction, and returns their ids.
func insertEvents(t *testing.T, n int, target uuid.UUID) []uuid.UUID {
	t.Helper()
	ids := make([]uuid.UUID, 0, n)
	for len(ids) < n {
		rows, err := st.DB.Query(t.Context(), `INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, target_type, target_id)
			SELECT $1, $2, 'user', 'resource.update', 'resource', $3 FROM generate_series(1, $4::int) RETURNING id`,
			st.OrgID, st.AliceID, target.String(), min(eventTx, n-len(ids)))
		require.NoError(t, err, "insert audit events")
		got, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err, "insert audit events")
		ids = append(ids, got...)
	}
	return ids
}

// deliveries tracks which of the inserted events reached the receiver and
// when the first and the last of them were seen.
type deliveries struct {
	want        map[uuid.UUID]bool // not delivered yet
	n, seen     int                // inserted; receiver uids already looked at
	first, last time.Time
}

func newDeliveries(ids []uuid.UUID) *deliveries {
	d := &deliveries{want: make(map[uuid.UUID]bool, len(ids)), n: len(ids)}
	for _, id := range ids {
		d.want[id] = true
	}
	return d
}

// add looks at the receiver's uids that arrived since the last look
// (from index d.seen on, in arrival order), seen at at.
func (d *deliveries) add(uids []uuid.UUID, at time.Time) {
	for _, id := range uids {
		if !d.want[id] {
			continue // another event, or a repeat
		}
		delete(d.want, id)
		if d.first.IsZero() {
			d.first = at
		}
		d.last = at
	}
	d.seen += len(uids)
}

// left is the number of inserted events not delivered yet.
func (d *deliveries) left() int { return len(d.want) }

// rate is the delivered events a second from the first delivery to the last;
// one poll interval is added to the span, so it is a lower bound.
func (d *deliveries) rate() float64 {
	return float64(d.n-d.left()) / (d.last.Sub(d.first) + exportPoll).Seconds()
}
