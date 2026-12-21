package usage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/usage/dbq"
)

const today = "2027-03-14"

var errRollback = errors.New("rollback")

// begin opens a transaction in org that ends with the test at the latest. A
// lock it waits for fails it after a second.
func (e *env) begin(t *testing.T, org uuid.UUID) pgx.Tx {
	t.Helper()
	return beginOn(t, e.pool, org)
}

// beginOn is begin on db, a pool or one connection of it.
func beginOn(t *testing.T, db interface {
	Begin(context.Context) (pgx.Tx, error)
}, org uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := db.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(t.Context()) })
	_, err = tx.Exec(t.Context(), "SELECT set_config('werbot.org_id', $1, true), set_config('lock_timeout', '1s', true)", org.String())
	require.NoError(t, err)
	return tx
}

// owner records the owner of A at noon.
func (e *env) owner(t *testing.T, tx pgx.Tx, s *seenSet) error {
	t.Helper()
	return record(t.Context(), tx, s, noon, e.a.ID, KindHuman, e.a.Owner)
}

func (e *env) ownerRow() []row { return []row{{e.a.ID, today, KindHuman, e.a.Owner}} }

// TestRecord: one row per subject and UTC day, whatever the number of
// actions; the next day and an agent get rows of their own.
func TestRecord(t *testing.T) {
	e, s := newEnv(t), &seenSet{}
	late := time.Date(2027, 3, 14, 23, 59, 30, 0, time.UTC)
	rec := func(now time.Time, kind Kind, subject uuid.UUID) {
		e.inOrg(t, e.a.ID, func(tx pgx.Tx) error { return record(t.Context(), tx, s, now, e.a.ID, kind, subject) })
	}
	for range 4 {
		rec(late, KindHuman, e.a.Owner)
	}
	assert.Equal(t, e.ownerRow(), e.rows(t))
	rec(late.In(time.FixedZone("", 3*60*60)), KindHuman, e.a.Owner)
	assert.Equal(t, e.ownerRow(), e.rows(t), "the day is the UTC one")
	rec(late.Add(time.Minute), KindHuman, e.a.Owner)
	rec(late.Add(time.Minute), KindAgent, e.a.Agent)
	assert.Equal(t, append(e.ownerRow(), row{e.a.ID, "2027-03-15", KindAgent, e.a.Agent},
		row{e.a.ID, "2027-03-15", KindHuman, e.a.Owner}), e.rows(t))
}

// TestRecordMembersOnly: a human is recorded only in an organization it is a
// member of, also by a system transaction, which sees every membership.
func TestRecordMembersOnly(t *testing.T) {
	e, s := newEnv(t), &seenSet{}
	e.system(t, func(tx pgx.Tx) error {
		require.NoError(t, e.owner(t, tx, s))
		return record(t.Context(), tx, s, noon, e.a.ID, KindHuman, e.b.Owner)
	})
	assert.Equal(t, e.ownerRow(), e.rows(t))
	assert.Len(t, s.xid, 1, "the set keeps nothing of who is no member")

	_, err := e.sys.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", e.a.ID, e.b.Owner)
	require.NoError(t, err)
	e.inOrg(t, e.a.ID, func(tx pgx.Tx) error { return record(t.Context(), tx, s, noon, e.a.ID, KindHuman, e.b.Owner) })
	assert.Len(t, e.rows(t), 2, "somebody who joins the same day is recorded from then on")
}

// TestRecordCacheSkipsSQL: a third transaction needs no query once the
// second one found the row of the first.
func TestRecordCacheSkipsSQL(t *testing.T) {
	e, s := newEnv(t), &seenSet{}
	for i, want := range []int64{1, 1, 0, 0} {
		e.inOrg(t, e.a.ID, func(tx pgx.Tx) error {
			before := e.queries.Load()
			err := e.owner(t, tx, s)
			assert.Equal(t, want, e.queries.Load()-before, "transaction %d", i+1)
			return err
		})
	}
	assert.Equal(t, e.ownerRow(), e.rows(t))
}

func TestRecordRollback(t *testing.T) {
	e, s := newEnv(t), &seenSet{}
	err := dbx.InOrg(t.Context(), e.pool, e.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		require.NoError(t, e.owner(t, tx, s))
		return errRollback
	})
	require.ErrorIs(t, err, errRollback)
	assert.Empty(t, e.rows(t))
	e.inOrg(t, e.a.ID, func(tx pgx.Tx) error { return e.owner(t, tx, s) })
	assert.Equal(t, e.ownerRow(), e.rows(t))
}

// TestRecordSameTxRollback: a transaction that finds its own row does not
// take it for a committed one, also after the set was emptied in between.
func TestRecordSameTxRollback(t *testing.T) {
	for name, between := range map[string]func(*seenSet){
		"set kept":    func(*seenSet) {},
		"set emptied": func(s *seenSet) { clear(s.xid) },
	} {
		t.Run(name, func(t *testing.T) {
			e, s := newEnv(t), &seenSet{}
			tx := e.begin(t, e.a.ID)
			require.NoError(t, e.owner(t, tx, s))
			between(s)
			require.NoError(t, e.owner(t, tx, s))
			require.NoError(t, e.owner(t, tx, s))
			require.NoError(t, tx.Rollback(t.Context()))
			require.Empty(t, e.rows(t))
			e.inOrg(t, e.a.ID, func(tx pgx.Tx) error { return e.owner(t, tx, s) })
			assert.Equal(t, e.ownerRow(), e.rows(t))
		})
	}
}

// TestRecordSavepointRollback: a savepoint takes its row back, the next
// action of the outer transaction records it again.
func TestRecordSavepointRollback(t *testing.T) {
	e, s := newEnv(t), &seenSet{}
	tx := e.begin(t, e.a.ID)
	sp, err := tx.Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, e.owner(t, sp, s))
	require.NoError(t, e.owner(t, sp, s))
	require.NoError(t, sp.Rollback(t.Context()))
	require.NoError(t, e.owner(t, tx, s))
	require.NoError(t, tx.Commit(t.Context()))
	assert.Equal(t, e.ownerRow(), e.rows(t))
}

// TestRecordNeverWaits: while a transaction that recorded a subject is open,
// others record the same subject and end, on the same replica and on another
// one. Whatever the first one does then, the subject has a row after the next
// action.
func TestRecordNeverWaits(t *testing.T) {
	for name, end := range map[string]func(pgx.Tx) error{
		"first commits":    func(tx pgx.Tx) error { return tx.Commit(t.Context()) },
		"first rolls back": func(tx pgx.Tx) error { return tx.Rollback(t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			e, s, other := newEnv(t), &seenSet{}, &seenSet{}
			first := e.begin(t, e.a.ID)
			require.NoError(t, e.owner(t, first, s))
			for _, replica := range []*seenSet{s, other} {
				second := e.begin(t, e.a.ID)
				require.NoError(t, e.owner(t, second, replica), "no wait for the open transaction")
				require.NoError(t, second.Commit(t.Context()))
			}
			require.Empty(t, e.rows(t), "control: the first transaction is still open")
			require.NoError(t, end(first))
			for _, replica := range []*seenSet{s, other} {
				e.inOrg(t, e.a.ID, func(tx pgx.Tx) error { return e.owner(t, tx, replica) })
				assert.Equal(t, e.ownerRow(), e.rows(t))
			}
		})
	}
}

// TestRecordOthersMeanwhile: an open transaction that recorded one person
// keeps nobody else from being recorded.
func TestRecordOthersMeanwhile(t *testing.T) {
	e, s := newEnv(t), &seenSet{}
	one, two := e.begin(t, e.a.ID), e.begin(t, e.a.ID)
	require.NoError(t, e.owner(t, one, s))
	require.NoError(t, record(t.Context(), two, s, noon, e.a.ID, KindHuman, e.a.Admin))
	require.NoError(t, two.Commit(t.Context()))
	require.NoError(t, one.Commit(t.Context()))
	assert.ElementsMatch(t, append(e.ownerRow(), row{e.a.ID, today, KindHuman, e.a.Admin}), e.rows(t))
}

// TestRecordRollbackFreesOthers: once a transaction rolled back, another
// connection records the person while the first one is still in use.
func TestRecordRollbackFreesOthers(t *testing.T) {
	e, s := newEnv(t), &seenSet{}
	conn, err := e.pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	tx := beginOn(t, conn, e.a.ID)
	require.NoError(t, e.owner(t, tx, s))
	require.NoError(t, tx.Rollback(t.Context()))
	require.Empty(t, e.rows(t))
	e.inOrg(t, e.a.ID, func(tx pgx.Tx) error { return e.owner(t, tx, s) })
	assert.Equal(t, e.ownerRow(), e.rows(t))
}

// TestRecordConcurrent: many short transactions of the same people at once,
// some of them rolled back in part or as a whole, never fail each other: one
// may see no row, get the lock and still meet the row of a transaction that
// ended in between. Every round is a new day, so nobody has a row yet.
func TestRecordConcurrent(t *testing.T) {
	const rounds, workers = 100, 12
	e, replicas := newEnv(t), [2]*seenSet{{}, {}}
	people := []uuid.UUID{e.a.Owner, e.a.Admin, e.a.Member}
	// all records everybody, then ends its (sub)transaction with end
	all := func(s *seenSet, now time.Time, end error) func(pgx.Tx) error {
		return func(tx pgx.Tx) error {
			for _, p := range people {
				if err := record(t.Context(), tx, s, now, e.a.ID, KindHuman, p); err != nil {
					return err
				}
			}
			return end
		}
	}
	// work rolls the transaction back in one case of four, a savepoint in another
	work := func(i int, s *seenSet, now time.Time) error {
		return dbx.InOrg(t.Context(), e.pool, e.a.ID, uuid.Nil, func(tx pgx.Tx) error {
			if i%4 == 1 {
				if err := pgx.BeginFunc(t.Context(), tx, all(s, now, errRollback)); !errors.Is(err, errRollback) {
					return err
				}
			}
			return all(s, now, map[bool]error{true: errRollback}[i%4 == 0])(tx)
		})
	}
	for r := range rounds {
		now := noon.AddDate(0, 0, r)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				if err := work(i, replicas[i%2], now); !errors.Is(err, errRollback) {
					assert.NoError(t, err)
				}
			})
		}
		wg.Wait()
		for _, s := range replicas {
			e.inOrg(t, e.a.ID, all(s, now, nil))
		}
	}
	assert.Len(t, e.rows(t), rounds*len(people))
}

// TestSeenSetBounds: the set is emptied on a new day and when it is full; an
// answer that comes after midnight does not mark the new day.
func TestSeenSetBounds(t *testing.T) {
	var s seenSet
	confirm := func(k key) {
		s.note(k, dbq.RecordSubjectRow{Xid: 1, Inserted: true})
		s.note(k, dbq.RecordSubjectRow{Xid: 2, Existed: true})
	}
	k := key{org: uuid.New(), subject: uuid.New(), kind: KindHuman, day: 1}
	confirm(k)
	require.True(t, s.committed(k))
	next := k
	next.day = 2
	assert.False(t, s.committed(next))
	confirm(next)
	assert.True(t, s.committed(next))
	assert.Len(t, s.xid, 1, "the day before is gone")

	for len(s.xid) < SeenCap {
		s.note(key{subject: uuid.New(), day: 2}, dbq.RecordSubjectRow{Xid: 1, Inserted: true})
	}
	confirm(next)
	assert.Len(t, s.xid, SeenCap, "a known key empties nothing")
	s.note(key{subject: uuid.New(), day: 2}, dbq.RecordSubjectRow{Xid: 1, Inserted: true})
	assert.Len(t, s.xid, 1)
}

// BenchmarkRecordCached: a subject recorded today costs no query (the
// transaction is nil) and no allocation.
func BenchmarkRecordCached(b *testing.B) {
	k := key{org: uuid.New(), subject: uuid.New(), kind: KindHuman, day: time.Now().Unix() / (24 * 60 * 60)}
	seen.note(k, dbq.RecordSubjectRow{Xid: 1, Inserted: true})
	seen.note(k, dbq.RecordSubjectRow{Xid: 2, Existed: true})
	b.ReportAllocs()
	for b.Loop() {
		if err := Record(b.Context(), nil, k.org, KindHuman, k.subject); err != nil {
			b.Fatal(err)
		}
	}
}
