package export

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// writeEvent writes one audit event of org (nil: no organization) in tx and returns its id and xid.
func writeEvent(t *testing.T, tx pgx.Tx, org *uuid.UUID, e auditlog.Event) (uuid.UUID, uint64) {
	t.Helper()
	ctx := t.Context()
	e.OrgID = org
	if e.ActorKind == "" {
		e.ActorKind = "system"
	}
	require.NoError(t, auditlog.Write(ctx, tx, e))
	var id uuid.UUID
	var xid uint64
	require.NoError(t, tx.QueryRow(ctx,
		"SELECT id, xid FROM audit_event WHERE xid = pg_current_xact_id() ORDER BY id DESC LIMIT 1").Scan(&id, &xid))
	return id, xid
}

// commitEvent writes e in its own committed transaction.
func commitEvent(t *testing.T, sys *pgxpool.Pool, org *uuid.UUID, e auditlog.Event) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pgx.BeginFunc(t.Context(), sys, func(tx pgx.Tx) error {
		id, _ = writeEvent(t, tx, org, e)
		return nil
	}))
	return id
}

// read runs one Read in an organization transaction.
func read(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, s Stream, from Cursor, limit int) (b Batch, err error) {
	err = dbx.InOrg(t.Context(), pool, org, uuid.Nil, func(tx pgx.Tx) (err error) {
		b, err = Read(t.Context(), tx, org, s, from, limit)
		return err
	})
	return b, err
}

// readOnce is read that fails the test on an error.
func readOnce(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, s Stream, from Cursor, limit int) Batch {
	t.Helper()
	b, err := read(t, pool, org, s, from, limit)
	require.NoError(t, err)
	return b
}

// readWant reads from the start until want events are visible: the xmin bound is
// cluster-wide, so an open transaction of a parallel test delays them. An
// error ends the wait at once.
func readWant(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, s Stream, want int) Batch {
	t.Helper()
	var b Batch
	var err error
	require.Eventually(t, func() bool {
		b, err = read(t, pool, org, s, Cursor{}, want+10)
		return err != nil || len(b.Events) >= want
	}, 20*time.Second, 20*time.Millisecond)
	require.NoError(t, err)
	require.Len(t, b.Events, want)
	return b
}

// readPages reads from the start limit events at a time until an empty batch.
func readPages(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, s Stream, limit int) []uuid.UUID {
	t.Helper()
	var got []uuid.UUID
	from := Cursor{}
	for range 10 {
		b := readOnce(t, pool, org, s, from, limit)
		if len(b.Events) == 0 {
			return got
		}
		got = append(got, ids(b.Events)...)
		from = Cursor{XID: b.NextXID, ID: b.NextID}
	}
	t.Fatal("readPages: more than 10 pages")
	return nil
}

func ids(es []Native) []uuid.UUID {
	out := make([]uuid.UUID, len(es))
	for i, e := range es {
		out[i] = e.ID
	}
	return out
}

func TestReadOrderAndCursor(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	org := dbtest.Org(t, pool)
	var want []uuid.UUID
	for range 5 {
		want = append(want, commitEvent(t, sys, &org, auditlog.Event{Action: "member.invite"}))
	}
	assert.Equal(t, want, ids(readWant(t, pool, org, StreamAudit, 5).Events))

	var got []uuid.UUID
	from := Cursor{}
	for _, n := range []int{2, 2, 1, 0} {
		b := readOnce(t, pool, org, StreamAudit, from, 2)
		require.Len(t, b.Events, n)
		got = append(got, ids(b.Events)...)
		if n == 0 {
			assert.Equal(t, from, Cursor{XID: b.NextXID, ID: b.NextID}, "an empty batch keeps the cursor")
			break
		}
		assert.Equal(t, b.Events[n-1].ID, b.NextID)
		from = Cursor{XID: b.NextXID, ID: b.NextID}
	}
	assert.Equal(t, want, got)
}

// writeQuery writes one query event of org in tx and returns its id and xid.
func writeQuery(t *testing.T, tx pgx.Tx, org uuid.UUID) (id uuid.UUID, xid uint64) {
	t.Helper()
	require.NoError(t, tx.QueryRow(t.Context(),
		"INSERT INTO query_event (org_id, session_id, t, kind) VALUES ($1, $2, now(), 'query') RETURNING id, xid",
		org, uuid.New()).Scan(&id, &xid))
	return id, xid
}

// writer writes one event of org into stream s in tx.
func writer(t *testing.T, s Stream, org uuid.UUID) func(tx pgx.Tx) (uuid.UUID, uint64) {
	return func(tx pgx.Tx) (uuid.UUID, uint64) {
		if s == StreamQueries {
			return writeQuery(t, tx, org)
		}
		return writeEvent(t, tx, &org, auditlog.Event{Action: "member.invite"})
	}
}

// TestReadReverseCommitOrder: transaction A takes its xid before B, writes
// e1 after B committed e2 (so e1 has the larger id) and commits last. While A
// is open nothing is read; then e1 comes first: (xid, id) order, not id
// order, and the cursor never passes A.
func TestReadReverseCommitOrder(t *testing.T) {
	for _, s := range []Stream{StreamAudit, StreamQueries} {
		t.Run(string(s), func(t *testing.T) {
			pool, _ := dbtest.New(t)
			org := dbtest.Org(t, pool)
			sys := dbtest.SystemPool(t, pool)
			ctx := t.Context()
			write := writer(t, s, org)

			txA, err := sys.Begin(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = txA.Rollback(context.Background()) })
			_, err = txA.Exec(ctx, "SELECT pg_current_xact_id()")
			require.NoError(t, err)

			var e2 uuid.UUID
			var xid2 uint64
			require.NoError(t, pgx.BeginFunc(ctx, sys, func(tx pgx.Tx) error {
				e2, xid2 = write(tx)
				return nil
			}))

			b := readOnce(t, pool, org, s, Cursor{}, 10)
			assert.Empty(t, b.Events, "B committed, but A with the earlier xid is still open")
			assert.Equal(t, Cursor{}, Cursor{XID: b.NextXID, ID: b.NextID})

			e1, xid1 := write(txA)
			require.Less(t, e2.String(), e1.String(), "e1 has the larger id")
			require.NoError(t, txA.Commit(ctx))
			b = readWant(t, pool, org, s, 2)
			assert.Equal(t, []uuid.UUID{e1, e2}, ids(b.Events))
			assert.Equal(t, []uint64{xid1, xid2}, []uint64{b.Events[0].XID, b.Events[1].XID}, "each event carries its xid")
			assert.Equal(t, Cursor{XID: xid2, ID: e2}, Cursor{XID: b.NextXID, ID: b.NextID})
			assert.Equal(t, []uuid.UUID{e1, e2}, readPages(t, pool, org, s, 1), "one at a time")
		})
	}
}

// TestReadSameXIDPages: the events of one transaction share an xid; pages
// cut inside it continue by id, none lost or repeated.
func TestReadSameXIDPages(t *testing.T) {
	for _, s := range []Stream{StreamAudit, StreamQueries} {
		t.Run(string(s), func(t *testing.T) {
			pool, _ := dbtest.New(t)
			org := dbtest.Org(t, pool)
			sys := dbtest.SystemPool(t, pool)
			write := writer(t, s, org)
			var want []uuid.UUID
			require.NoError(t, pgx.BeginFunc(t.Context(), sys, func(tx pgx.Tx) error {
				for range 3 {
					id, _ := write(tx)
					want = append(want, id)
				}
				return nil
			}))
			readWant(t, pool, org, s, 3)
			assert.Equal(t, want, readPages(t, pool, org, s, 2))
		})
	}
}

// TestReadOrgIsolation: events of another organization, events without one
// and enrichment rows of another organization never reach the reader.
func TestReadOrgIsolation(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.Seed(t, pool), dbtest.Seed(t, pool)
	bAgent := dbtest.Agent(t, pool, b.OrgID, b.OwnerID, "claude")
	bRun := dbtest.AgentRun(t, pool, b.OrgID, bAgent, 10, 1)
	bSession := b.StartSession(t, pool, b.MemberID)

	commitEvent(t, sys, &b.OrgID, auditlog.Event{Action: "member.invite"})
	commitEvent(t, sys, nil, auditlog.Event{Action: "setup.done"})
	mine := commitEvent(t, sys, &a.OrgID, auditlog.Event{Action: "session.deny", TargetType: "resource",
		TargetID: b.ResourceID.String(), Data: map[string]any{"session_id": bSession, "agent_run_id": bRun}})
	terminate := commitEvent(t, sys, &a.OrgID, auditlog.Event{Action: "session.terminate", TargetType: "session", TargetID: bSession.String()})

	got := readWant(t, pool, a.OrgID, StreamAudit, 2)
	require.Equal(t, []uuid.UUID{mine, terminate}, ids(got.Events))
	for _, n := range got.Events {
		assert.Equal(t, a.OrgID, n.OrgID)
		assert.Empty(t, n.Target.Name, "resource of org B")
		assert.Empty(t, n.Target.ResourceType, "resource of org B")
		assert.Empty(t, n.SessionKind, "session of org B")
		assert.Empty(t, n.Actor.Agent, "agent of org B")
	}
}

// TestReadAssignsNoXID: Read never assigns an xid to the caller's
// transaction, so a running export never holds back the xmin bound.
func TestReadAssignsNoXID(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	org := dbtest.Org(t, pool)
	commitEvent(t, sys, &org, auditlog.Event{Action: "member.invite"})
	require.NoError(t, dbx.InOrg(t.Context(), pool, org, uuid.Nil, func(tx pgx.Tx) error {
		for _, s := range []Stream{StreamAudit, StreamQueries} {
			if _, err := Read(t.Context(), tx, org, s, Cursor{}, 10); err != nil {
				return err
			}
		}
		var xid *uint64
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_current_xact_id_if_assigned()").Scan(&xid))
		assert.Nil(t, xid)
		return nil
	}))
}

func TestReadUnknownStream(t *testing.T) {
	pool, _ := dbtest.New(t)
	org := dbtest.Org(t, pool)
	err := dbx.InOrg(t.Context(), pool, org, uuid.Nil, func(tx pgx.Tx) error {
		_, err := Read(t.Context(), tx, org, "sessions", Cursor{}, 10)
		return err
	})
	require.ErrorContains(t, err, `unknown stream "sessions"`)
}
