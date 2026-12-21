package usage

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/usage/dbq"
)

// SeenCap is how many subjects of a day a replica remembers as recorded.
const SeenCap = 100_000

// key names a row of usage_daily; day counts UTC days since 1970.
type key struct {
	org, subject uuid.UUID
	kind         Kind
	day          int64
}

// seenSet spares Record its query once the row of a key is committed. A key
// maps to 0 for such a row, else to the transaction that inserted the row or
// saw it first: that one may still roll back, so only a later transaction
// that sees the row proves it committed.
//
// ponytail: emptied on a new day or when full, no LRU: a miss costs one query.
type seenSet struct {
	mu  sync.RWMutex
	day int64
	xid map[key]uint64
}

var seen seenSet

func (s *seenSet) committed(k key) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	xid, ok := s.xid[k]
	return ok && xid == 0
}

// note takes the answer of the query of k in transaction r.Xid. A row the
// transaction finds without an entry in the set may be its own (the set was
// emptied since), so it is not taken for committed.
func (s *seenSet) note(k key, r dbq.RecordSubjectRow) {
	if !r.Inserted && !r.Existed { // no member, or another transaction is about to insert it
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	first, ok := s.xid[k]
	if s.xid == nil || k.day != s.day || !ok && len(s.xid) >= SeenCap {
		s.day, s.xid, ok = k.day, map[key]uint64{}, false
	}
	if r.Existed && ok && first != r.Xid {
		s.xid[k] = 0
		return
	}
	s.xid[k] = r.Xid
}

// Record marks subjectID active in orgID today (UTC), in the transaction of
// the action: a rollback takes the mark back. It never waits for another
// transaction. A human who is no member of orgID is not recorded. While
// another transaction that records the same subject is open, Record leaves
// the row to it; if that one rolls back, the next action is recorded.
func Record(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, kind Kind, subjectID uuid.UUID) error {
	return record(ctx, tx, &seen, time.Now(), orgID, kind, subjectID)
}

func record(ctx context.Context, tx pgx.Tx, s *seenSet, now time.Time, orgID uuid.UUID, kind Kind, subjectID uuid.UUID) error {
	k := key{org: orgID, subject: subjectID, kind: kind, day: now.Unix() / (24 * 60 * 60)}
	if s.committed(k) {
		return nil
	}
	row, err := dbq.New(tx).RecordSubject(ctx, dbq.RecordSubjectParams{OrgID: orgID, Day: date(now), Kind: string(kind),
		SubjectID: subjectID, LockKey: fmt.Sprintf("werbot_usage:%s:%d:%s:%s", orgID, k.day, kind, subjectID)})
	if err != nil {
		return fmt.Errorf("usage: record: %w", err)
	}
	s.note(k, row)
	return nil
}
