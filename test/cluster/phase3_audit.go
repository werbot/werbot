//go:build cluster || load || redteam

package cluster

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// UpdateLabels changes the labels of the resources ids n times in all,
// one worker per resource so the updates never wait on one row; every
// update writes one audit event.
func (s *Stand) UpdateLabels(t testing.TB, ids []uuid.UUID, n int) {
	t.Helper()
	ctx := context.Background()
	var failed atomic.Int64
	var wg sync.WaitGroup
	for w, id := range ids {
		got, err := s.Edge.Resources.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: id.String()}))
		require.NoError(t, err)
		r := got.Msg.GetResource()
		wg.Go(func() {
			for i := w; i < n; i += len(ids) {
				if _, err := s.Edge.Resources.UpdateResource(ctx, connect.NewRequest(&werbotv1.UpdateResourceRequest{Id: r.GetId(),
					Name: r.GetName(), GatewayId: r.GetGatewayId(), Config: r.GetConfig(), Labels: map[string]string{"export": strconv.Itoa(i)}})); err != nil {
					failed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	require.Zero(t, failed.Load(), "failed resource updates")
}

// AuditEvents are the ids of the organization's audit events of the audit
// category (export.CategoryOf) created in [from, to), in (xid, id) order.
func (s *Stand) AuditEvents(t testing.TB, from, to time.Time) []uuid.UUID {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT id FROM audit_event WHERE org_id = $1 AND created_at >= $2 AND created_at < $3
		AND action NOT LIKE 'session.%' AND action NOT LIKE 'recording.%' ORDER BY xid, id`, s.OrgID, from, to)
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	return ids
}

// CaughtUp reports whether the audit cursor of sink is at or past event.
func (s *Stand) CaughtUp(t testing.TB, sink, event uuid.UUID) bool {
	t.Helper()
	var ok bool
	require.NoError(t, s.DB.QueryRow(context.Background(), `SELECT (s.cursor_xid, s.cursor_id) >= (e.xid, e.id)
		FROM audit_sink s, audit_event e WHERE s.id = $1 AND e.id = $2`, sink, event).Scan(&ok))
	return ok
}

// FirstSeen are the ids of want in the order of their first occurrence in got.
func FirstSeen(want, got []uuid.UUID) []uuid.UUID {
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

// HostOf is the live host registered as resource.
func (s *Stand) HostOf(t testing.TB, resource uuid.UUID) *werbotv1.Host {
	t.Helper()
	res, err := s.Edge.Hosts.ListHosts(context.Background(), connect.NewRequest(&werbotv1.HostServiceListHostsRequest{}))
	require.NoError(t, err)
	for _, h := range res.Msg.GetHosts() {
		if h.GetResourceId() == resource.String() && h.GetRevokedAt() == nil {
			return h
		}
	}
	t.Fatalf("no live host registered as %s", resource)
	return nil
}
