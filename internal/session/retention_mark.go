package session

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk/recordings"
)

// errHoldsChanged means that a legal hold of the organization was set, changed or released
// after the question for it, or that somebody does that now.
var errHoldsChanged = errors.New("the legal holds changed meanwhile")

// errTurnOver means that the turn of the organization ended before it was decided whether a
// recording goes.
var errTurnOver = errors.New("the turn is over")

// markStale is the age of a mark whose pass is over, however it ended: more than
// recordingRetentionTimeout. A younger one can be that of a pass which deletes now.
const markStale = 10 * time.Minute

// begin decides whether the recording r of row goes and then marks it as being deleted;
// false: it stays for this pass. A lock hook that holds it, an answer that cannot be read
// and holds that changed since the question keep it. One that an earlier pass had marked
// and that has to stay loses the mark (keepRest). The errors are ErrLeftHolds and
// errPlanChanged: nothing was marked.
func (p *retentionPass) begin(ctx context.Context, o *orgRecordings, row dueRecording, r recordings.Recording, term planTerm, t *tally) (goes bool, err error) {
	var seen string
	if err := dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		seen, err = p.locks.holdsOf(ctx, tx, r.OrgID, false)
		return err
	}); err != nil {
		return false, err
	}
	held, err := p.locks.Held(ctx, r)
	switch {
	case errors.Is(err, ErrLeftHolds):
		return false, err
	case err != nil:
		p.skip("failed", &t.failed) // kept; the hold is asked again next pass
		return false, nil
	case held:
		p.skip("held", &t.held)
	}
	if held || !row.Due {
		return false, p.keepRest(ctx, o, row, r, t)
	}
	if err := term.check(); err != nil {
		return false, errors.Join(errPlanChanged, err)
	}
	goes, err = p.mark(ctx, row, seen)
	if errors.Is(err, errHoldsChanged) {
		p.skip("failed", &t.failed)
		return false, nil
	}
	return goes, err
}

// mark marks the recording of row as being deleted, unless it got a chunk or its manifest
// since it was read, or gets one now, or its session has another end (false), or the holds of its organization are not
// what they were at the question any more (errHoldsChanged). Whoever sets a hold waits for
// the end of this transaction only and then sees the mark. The lock on the holds comes last
// and does not wait.
func (p *retentionPass) mark(ctx context.Context, row dueRecording, seen string) (marked bool, err error) {
	err = dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) error {
		n, err := dbq.New(tx).MarkRecordingDeleting(ctx, dbq.MarkRecordingDeletingParams{
			SessionID: row.SessionID, OrgID: row.OrgID, Chunks: row.Chunks, Finished: row.ManifestVersion != nil, SessionEnded: row.SessionEnded})
		if marked = n == 1; err != nil || !marked {
			return err
		}
		holds, err := p.locks.holdsOf(ctx, tx, row.OrgID, true)
		if err == nil && holds != seen {
			err = errHoldsChanged
		}
		return err
	})
	return marked && err == nil, err
}

// keepRest takes the stale mark off a recording that stays, so that it takes chunks and
// counts for holds again. When some of its chunks are gone it is incomplete from then on, with
// one recording.incomplete event.
//
// ponytail: it reads the chunks up to the first that is missing, all of them when the
// earlier pass deleted none, for half a turn at most in each page, so that the recordings
// that go get the other half. One that needs longer keeps its mark, and so do the later ones of its
// page; a request that only asks for the objects would be faster.
//
// As in expire, a failure of an own bucket is no error of the pass.
func (p *retentionPass) keepRest(ctx context.Context, o *orgRecordings, row dueRecording, r recordings.Recording, t *tally) error {
	left := p.limit/2 - t.looked
	if !row.Stale || left <= 0 {
		return nil
	}
	began := time.Now()
	reading, cancel := context.WithTimeout(ctx, left)
	defer cancel()
	whole, err := p.whole(reading, row)
	t.looked += time.Since(began)
	if err != nil && ctx.Err() == nil && isOwn(row.Store) {
		o.warn(ctx, err)
		return nil
	}
	if err != nil {
		return err
	}
	return dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) error {
		n, err := dbq.New(tx).UnmarkRecording(ctx, dbq.UnmarkRecordingParams{Whole: whole, SessionID: r.SessionID, OrgID: r.OrgID, StaleSecs: markStale.Seconds()})
		if err != nil || n == 0 || whole {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &r.OrgID, ActorKind: "system", Action: "recording.incomplete",
			TargetType: "session", TargetID: r.SessionID.String()})
	})
}

// whole reports whether the store has every chunk of row. A damaged one is there.
func (p *retentionPass) whole(ctx context.Context, row dueRecording) (bool, error) {
	chunks, err := p.reader(ctx, row.OrgID, row.SessionID, storedChunks{row.Store, row.EncVersion, row.EncKey, row.ChunkVersions})
	if err != nil {
		return false, err
	}
	read, stop := chunks.ahead(ctx, int(row.Chunks))
	defer stop()
	_, _, err = chunks.copy(ctx, int(row.Chunks), func(ctx context.Context, seq int) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err // a file system does not look at it
		}
		gz, err := read(ctx, seq)
		if errors.Is(err, ErrChunkDamaged) {
			read, err = chunks.readSafely, nil // ahead reads no further than an error: one by one from here
		}
		return gz, err
	}, io.Discard)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// WithHolds sets who reads the legal holds in the database: one value that is another one
// when any active hold of the organization is, and "" without a hold. With lock nobody can
// set, change or release one before tx ends; it does not wait for whoever does that, but
// fails with the code of a lock timeout.
func (l *Locks) WithHolds(of func(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lock bool) (string, error)) {
	l.holds = of
}

// holdsOf is the function of WithHolds. A lock that is not free is errHoldsChanged, any other
// error ErrLeftHolds.
func (l *Locks) holdsOf(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lock bool) (string, error) {
	if l == nil || l.holds == nil {
		return "", nil
	}
	holds, err := l.holds(ctx, tx, orgID, lock)
	switch {
	case err == nil:
		return holds, nil
	case lock && apperr.IsBusy(err):
		return "", errHoldsChanged
	}
	return "", errors.Join(ErrLeftHolds, err)
}
