package orglife

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/recstore"
)

// writeRecordings adds the recordings of sessions to a and returns those that it
// could not. Only what is known for sure skips a recording: its storage or its
// key is not there any more, or its chunks are missing or damaged. A storage or a
// database that does not answer, or refuses, is an error of the attempt.
//
// A recording that was deleted meanwhile, because its retention ended, is neither
// in the archive nor skipped: nothing of the organization is missing without it.
// ownQueue says that the job may wait for the own bucket of the organization. It is
// the part of an attempt that must not stand still: before it the database works, and
// after it the storage has timeouts of its own for the rest of the archive.
func (e *Exports) writeRecordings(ctx context.Context, a *archive, org uuid.UUID, sessions []uuid.UUID, ownQueue bool) ([]SkippedRecording, error) {
	defer a.progress.watch()()
	var tried []SkippedRecording
	deleted := 0
	for _, id := range sessions {
		reason, err := e.tryRecording(ctx, a, org, id, ownQueue)
		switch {
		case errors.Is(err, errRecordingDeleted):
			delete(a.failed, id) // of a read that failed before the row went
			deleted++
		case err != nil:
			return nil, fmt.Errorf("orglife: export: recording %s: %w", id, err)
		case reason != "":
			tried = append(tried, SkippedRecording{SessionID: id, Reason: reason})
		}
		a.progress.add(0, 0, 1, 0)
	}
	skipped, err := e.withoutDeleted(ctx, a, org, tried)
	if err != nil {
		return nil, err
	}
	deleted += len(tried) - len(skipped)
	if added := addedRecordings(a); added+len(skipped)+deleted != len(sessions) {
		return nil, fmt.Errorf("orglife: export: of %d recordings %d are in the archive, %d skipped and %d deleted", len(sessions), added, len(skipped), deleted)
	}
	if deleted > 0 {
		e.logger.InfoContext(ctx, "organization export: recordings were deleted while it was made and are not in it", "org_id", org, "recordings", deleted)
	}
	return skipped, nil
}

// addedRecordings counts the recordings that a lists.
func addedRecordings(a *archive) (n int) {
	for _, f := range a.files {
		if strings.HasPrefix(f.Path, recordingsDir) {
			n++
		}
	}
	return n
}

// tryRecording is writeRecording, made again when a read failed: an export of
// hours must not begin again because one answer did not come.
func (e *Exports) tryRecording(ctx context.Context, a *archive, org, id uuid.UUID, ownQueue bool) (reason string, err error) {
	for try := 1; ; try++ {
		reason, err = e.writeRecording(ctx, a, org, id, ownQueue)
		if err == nil || errors.Is(err, errRecordingDeleted) || errors.Is(err, errOtherQueue) ||
			a.err != nil || ctx.Err() != nil || try == recordingTries {
			return reason, err
		}
		e.logger.WarnContext(ctx, "organization export: a recording is read again", "org_id", org, "session_id", id, "err", withoutRows(err))
		select {
		case <-ctx.Done():
			return "", err
		case <-time.After(e.pause):
		}
	}
}

// writeRecording adds the recording of session id to a, or returns the reason why
// it is skipped. It reads the row now: the recording may have been finished or
// deleted since the list was made. Then it is errRecordingDeleted.
func (e *Exports) writeRecording(ctx context.Context, a *archive, org, id uuid.UUID, ownQueue bool) (reason string, err error) {
	var (
		store      string
		encVersion int16
		finished   bool
	)
	err = dbx.InOrg(ctx, e.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT store, enc_version, final_hash IS NOT NULL FROM recording WHERE org_id = $1 AND session_id = $2", org, id).
			Scan(&store, &encVersion, &finished)
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", errRecordingDeleted
	case err != nil:
		return "", err
	case !finished:
		return SkipNotFinished, nil
	}
	// Chunks has the same code for a storage that was removed and one that is down.
	if _, err := e.stores.Bucket(ctx, org, store, encVersion); err != nil {
		if errors.Is(err, apperr.ErrUnavailable) {
			return SkipStorageRemoved, nil
		}
		return skipReason(err)
	}
	if strings.HasPrefix(store, kindOwn) && !ownQueue { // the bucket was set after the job began
		return "", errOtherQueue
	}
	manifest, err := e.rec.ManifestBody(ctx, org, id)
	if err != nil {
		return "", e.deletedIf(ctx, org, id, err)
	}
	err = a.addRecording(id, manifest, func(add func(seq int, gz []byte) error) error {
		return e.deletedIf(ctx, org, id, e.rec.Chunks(ctx, org, id, add))
	})
	if a.err != nil { // a file that is missing there is not a chunk
		return "", a.err
	}
	return skipReason(err)
}

// deletedIf is errRecordingDeleted when err of a recordingReader says that there
// is no such recording and its row is gone, else err.
func (e *Exports) deletedIf(ctx context.Context, org, id uuid.UUID, err error) error {
	if !errors.Is(err, apperr.ErrNotFound) {
		return err
	}
	left, rowErr := e.present(ctx, org, []uuid.UUID{id})
	if rowErr != nil {
		return rowErr
	}
	if left[id] {
		return err
	}
	return errRecordingDeleted
}

// present are the sessions of ids that have a recording of org.
func (e *Exports) present(ctx context.Context, org uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := make(map[uuid.UUID]bool, len(ids))
	err := dbx.InOrg(ctx, e.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT session_id FROM recording WHERE org_id = $1 AND session_id = ANY($2)", org, ids)
		if err != nil {
			return err
		}
		left, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		for _, id := range left {
			out[id] = true
		}
		return err
	})
	return out, err
}

// skipReason is the reason to skip a recording that cannot be read with err; any
// other err comes back.
func skipReason(err error) (string, error) {
	switch {
	case isKeyLost(err):
		return SkipKeyLost, nil
	case errors.Is(err, fs.ErrNotExist):
		return SkipChunkMissing, nil
	case errors.Is(err, recstore.ErrChunkDamaged), errors.Is(err, recstore.ErrChain):
		return SkipChainMismatch, nil
	}
	return "", err
}

// withoutDeleted leaves out of skipped what was deleted by now: retention deletes
// the objects of a recording before its row, so its chunks were missing.
func (e *Exports) withoutDeleted(ctx context.Context, a *archive, org uuid.UUID, skipped []SkippedRecording) ([]SkippedRecording, error) {
	ids := make([]uuid.UUID, len(skipped))
	for i, s := range skipped {
		ids[i] = s.SessionID
	}
	stays, err := e.present(ctx, org, ids)
	if err != nil {
		return nil, err
	}
	out := []SkippedRecording{}
	for _, s := range skipped {
		if stays[s.SessionID] {
			out = append(out, s)
			continue
		}
		deleted := func(func(int, []byte) error) error { return errRecordingDeleted }
		if err := a.addRecording(s.SessionID, nil, deleted); !errors.Is(err, errRecordingDeleted) {
			return nil, err
		}
	}
	return out, nil
}
