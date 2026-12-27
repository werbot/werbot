package session_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// holdRig is a recording of A with retention, and the table of legal holds with a hook
// that asks it, as the module worm does.
type holdRig struct {
	recEnv
	b     dbtest.Fixture
	locks *session.Locks
	asked func() // runs after the hook has read its answer
}

func newHoldRig(t *testing.T) *holdRig {
	t.Helper()
	r := &holdRig{recEnv: newRecEnv(t), locks: session.NewLocks()}
	r.b = dbtest.Seed(t, r.pool)
	r.keep30Days(t, r.f.OrgID, r.b.OrgID)
	_, err := dbtest.OwnerPool(t, r.pool).Exec(t.Context(), `CREATE TABLE ee_legal_hold (id uuid PRIMARY KEY DEFAULT uuidv7(),
			org_id uuid NOT NULL REFERENCES organization ON DELETE CASCADE, session_ids uuid[] NOT NULL,
			from_ts timestamptz NOT NULL DEFAULT '2020-01-01', to_ts timestamptz NOT NULL DEFAULT '2100-01-01', released_at timestamptz);
		SELECT werbot_org_rls('ee_legal_hold')`)
	require.NoError(t, err)
	r.locks.Add(tableHook{r}, off)
	r.locks.WithHolds(orglife.HoldsOf)
	return r
}

type tableHook struct{ r *holdRig }

func (tableHook) OnFinish(context.Context, recordings.Recording) (time.Time, error) {
	return time.Time{}, nil
}
func (tableHook) HoldWindows(context.Context) ([]recordings.Window, error) { return nil, nil }

func (h tableHook) Held(ctx context.Context, rec recordings.Recording) (held bool, err error) {
	err = h.r.sys.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ee_legal_hold WHERE org_id = $1 AND $2 = ANY(session_ids)
		AND released_at IS NULL AND from_ts < $3 AND to_ts > $4)`, rec.OrgID, rec.SessionID, rec.EndedAt, rec.StartedAt).Scan(&held)
	if asked := h.r.asked; asked != nil {
		h.r.asked = nil
		asked()
	}
	return held, err
}

const insertHold = "INSERT INTO ee_legal_hold (org_id, session_ids) VALUES ($1, ARRAY[$2::uuid])"

// hold sets a hold on the session sid of org as the module does, and reports whether it
// counts the recording as whole.
func (r *holdRig) hold(ctx context.Context, org, sid uuid.UUID) (whole bool, err error) {
	err = pgx.BeginFunc(ctx, r.sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, insertHold, org, sid); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM recording WHERE session_id = $1 AND deleting_at IS NULL AND incomplete_at IS NULL)", sid).Scan(&whole)
	})
	return whole, err
}

func (r *holdRig) setHold(t *testing.T, org, sid uuid.UUID) (whole bool) {
	t.Helper()
	whole, err := r.hold(t.Context(), org, sid)
	require.NoError(t, err)
	return whole
}

func (r *holdRig) release(t *testing.T) {
	t.Helper()
	r.exec(t, "UPDATE ee_legal_hold SET released_at = now()")
}

// marks are the two columns of the recording of A.
func (r *holdRig) marks(t *testing.T) (deleting, incomplete bool) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT deleting_at IS NOT NULL, incomplete_at IS NOT NULL FROM recording WHERE session_id = $1", r.sid).Scan(&deleting, &incomplete))
	return deleting, incomplete
}

// later makes the mark that a pass left as old as it is for the next one.
func (r *holdRig) later(t *testing.T) {
	t.Helper()
	r.exec(t, "UPDATE recording SET deleting_at = now() - interval '1 day' WHERE deleting_at IS NOT NULL")
}

func (r *holdRig) incompleteEvents(t *testing.T, org uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'recording.incomplete'", org).Scan(&n))
	return n
}

// interrupted deletes the first objects of a recording only, and then fails; then, when
// set, runs at its first call.
type interrupted struct {
	session.RecordingStore
	objects int
	then    func()
	calls   int
}

func (s *interrupted) Delete(ctx context.Context, org, sid uuid.UUID, objects []recordings.Object) error {
	if s.calls++; s.calls == 1 && s.then != nil {
		s.then()
	}
	n := min(s.objects, len(objects))
	s.objects -= n
	if err := s.RecordingStore.Delete(ctx, org, sid, objects[:n]); err != nil {
		return err
	}
	if n < len(objects) {
		return context.Canceled
	}
	return nil
}
