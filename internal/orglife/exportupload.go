package orglife

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/recstore"
)

// errUploadPanic is a panic of the upload; the log has what it was.
var errUploadPanic = errors.New("orglife: export: internal error of the upload")

// upload writes the archive into the object of the export and returns the size of
// the object and the number of skipped recordings. Every byte goes to the storage
// sealed and at once: a bucket gets it in parts, and the archive needs no disk here.
// The file store has the whole of it on the disk of the server, beside the exports
// that are ready. Without the whole archive there is no object.
func (e *Exports) upload(ctx context.Context, a ExportArgs, t *exportTarget, ownQueue bool) (size int64, skipped int, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	archived, sink := io.Pipe()
	type result struct {
		size int64
		err  error
	}
	stored := make(chan result, 1)
	go func() {
		n, err := e.put(ctx, a, t.bucket, archived)
		_ = archived.CloseWithError(err) // ends the writer
		cancel(nil)                      // and what it reads now, which has no place to go
		stored <- result{n, err}
	}()
	defer func() {
		_ = sink.CloseWithError(io.ErrUnexpectedEOF) // when writeArchive panics; else it is closed
		object := <-stored
		size = object.size
		if object.err != nil {
			err = object.err // it has the error of the writer, and that of the abort
		}
		if err != nil && errors.Is(context.Cause(ctx), errStandsStill) {
			err = fmt.Errorf("%w: %w", errStandsStill, err)
		}
	}()
	progress := &exportProgress{stop: func() { cancel(errStandsStill) }}
	x := newArchive(io.MultiWriter(sink, progress), t.aead, a.ExportID, e.tmpDir)
	x.temp, x.progress = e.temp, progress
	skipped, err = e.writeArchive(ctx, a, x, ownQueue)
	_ = sink.CloseWithError(err)
	return 0, skipped, err // the size comes with the end of the upload
}

// put stores r as the object of the export. It runs in a goroutine of its own and
// reads answers of a bucket, so a panic is its error: nobody else would recover it,
// and it would end the server.
func (e *Exports) put(ctx context.Context, a ExportArgs, b recstore.Bucket, r io.Reader) (size int64, err error) {
	defer func() {
		if p := recover(); p != nil {
			e.logger.ErrorContext(ctx, "organization export: the upload panicked", "org_id", a.Org, "export_id", a.ExportID, "panic", p, "stack", string(debug.Stack()))
			size, err = 0, errUploadPanic
		}
	}()
	return b.PutObject(ctx, exportKey(a), r)
}

// writeArchive fills and ends the archive of the organization. The tables come
// first: a recording that their rows call finished is then in the archive, in the
// list of skipped ones or was deleted since, and complete means that.
func (e *Exports) writeArchive(ctx context.Context, x ExportArgs, a *archive, ownQueue bool) (skipped int, err error) {
	if err := os.MkdirAll(e.tmpDir, 0o700); err != nil {
		return 0, err
	}
	if err := writeRows(ctx, e.pool, a, x.Org); err != nil {
		return 0, err
	}
	list, err := e.listRecordings(ctx, x.Org)
	if err != nil {
		return 0, err
	}
	m := ExportManifest{OrgID: x.Org, SchemaVersion: list.schema, CreatedAt: list.at.UTC()}
	if m.SkippedRecordings, err = e.writeRecordings(ctx, a, x.Org, list.sessions, ownQueue); err != nil {
		return 0, err
	}
	return len(m.SkippedRecordings), a.close(m, list.running)
}

// recordingList is what an organization has recorded at one moment.
type recordingList struct {
	at       time.Time
	schema   int64       // version of the database
	sessions []uuid.UUID // that have ended or whose recording is finished
	running  int         // the other recordings
}

// listRecordings lists the unfinished recordings last, and the oldest first.
func (e *Exports) listRecordings(ctx context.Context, org uuid.UUID) (l recordingList, err error) {
	const from = " FROM recording r JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id WHERE r.org_id = $1 AND "
	err = dbx.InOrgReadOnly(ctx, e.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT now(), (SELECT max(version_id) FROM goose_db_version WHERE is_applied), (SELECT count(*)"+
			from+"r.final_hash IS NULL AND s.ended_at IS NULL)", org).Scan(&l.at, &l.schema, &l.running); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, "SELECT r.session_id"+from+"(r.final_hash IS NOT NULL OR s.ended_at IS NOT NULL) ORDER BY r.final_hash IS NULL, s.started_at, s.id", org)
		if err != nil {
			return err
		}
		l.sessions, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		return err
	})
	return l, err
}
