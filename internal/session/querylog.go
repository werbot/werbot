package session

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/dbq"
)

// MaxQueryText caps query_event.text in bytes.
const MaxQueryText = 4096

// maxQuerylogLine bounds the head kept of a line reassembled across chunks.
// A gateway line has no fixed size: tables come from up to 1 MiB of SQL, a
// pg statement name is unbounded, and json.Marshal escapes some bytes
// six-fold. Past the cap the rest of the line is read and discarded; its row
// comes from the fields that decode before the cut, so no line is dropped
// for its size (Ruling T4-d). In the gateway's key order (dbproxy line) t
// and kind come first, then decision, classes, rows, bytes, duration_us and
// sha256, then sql or command, db, error and tables, then params, statement
// and policy_ids. Text, params and statement are capped at 64 KiB each, so a
// cut row keeps its classes and decision; it can lack its error and tables
// and is marked with lineTruncated (Ruling T4-e).
const maxQuerylogLine = 1 << 20

// lineTruncated marks in query_event.error a row built from a cut line.
const lineTruncated = "querylog line truncated"

// querylogSnooze is how long a job waits for the chunk that ends its last line.
const querylogSnooze = 30 * time.Second

// JobInserter enqueues River jobs in a transaction; *river.Client[pgx.Tx] implements it.
type JobInserter interface {
	InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error)
}

// QuerylogIngestArgs is the querylog.ingest job of chunk Chunk of a session
// of organization Org.
type QuerylogIngestArgs struct {
	Org       uuid.UUID `json:"org_id"`
	SessionID uuid.UUID `json:"session_id"`
	Chunk     int       `json:"chunk"`
}

// Kind implements river.JobArgs.
func (QuerylogIngestArgs) Kind() string { return "querylog.ingest" }

// InsertOpts runs the job in the export queue, unless querylogQueue says
// otherwise, once per chunk, until it succeeds.
func (QuerylogIngestArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueExport, MaxAttempts: math.MaxInt16, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

// querylogQueue is the queue of querylog.ingest for a recording in the store
// kind. An own bucket can hang on each chunk, and there is no limit of chunks.
func querylogQueue(kind string) string {
	if isOwn(kind) {
		return jobs.QueueQuerylogOwn
	}
	return jobs.QueueExport
}

// QuerylogWorker writes the lines of a querylog chunk to query_event.
type QuerylogWorker struct {
	river.WorkerDefaults[QuerylogIngestArgs]
	chunkAccess
	pool   *pgxpool.Pool
	logger *slog.Logger
}

// NewQuerylogWorker returns the querylog.ingest worker.
func NewQuerylogWorker(pool *pgxpool.Pool, stores Stores, keys *orgkey.Keys, logger *slog.Logger) *QuerylogWorker {
	return &QuerylogWorker{chunkAccess: chunkAccess{stores, keys}, pool: pool, logger: logger}
}

// Work reads the recording row in one short transaction, the store outside
// any, then inserts the rows and completes the job in one transaction, so a
// retry never inserts a line twice (Ruling G12). A recording that is gone
// (retention) leaves nothing to do. One that cannot be read, also for its data
// key, fails the job, which River repeats until it can.
func (w *QuerylogWorker) Work(ctx context.Context, job *river.Job[QuerylogIngestArgs]) error {
	a := job.Args
	var rec dbq.QuerylogRecordingRow
	err := dbx.InOrg(ctx, w.pool, a.Org, uuid.Nil, func(tx pgx.Tx) (err error) {
		rec, err = dbq.New(tx).QuerylogRecording(ctx, dbq.QuerylogRecordingParams{SessionID: a.SessionID, OrgID: a.Org})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	chunks, err := w.reader(ctx, a.Org, a.SessionID, storedChunks{rec.Store, rec.EncVersion, rec.EncKey, rec.ChunkVersions})
	if err != nil {
		return err
	}
	// The server ends the session of a silent gateway, which goes on: what counts then is
	// how long the next chunk is missing.
	rec.Abandoned = rec.Abandoned && time.Since(job.CreatedAt) >= 24*time.Hour
	raw, err := w.ownedLines(ctx, a, rec, chunks)
	if err != nil {
		return err
	}
	rows, skipped := parseQuerylogChunk(raw, rec.StartedAt)
	if skipped > 0 {
		w.logger.Warn("querylog lines skipped", "session_id", a.SessionID, "chunk", a.Chunk, "skipped", skipped)
	}
	events, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return dbx.InOrg(ctx, w.pool, a.Org, uuid.Nil, func(tx pgx.Tx) error {
		arg := dbq.InsertQueryEventsParams{OrgID: a.Org, SessionID: a.SessionID, Events: events}
		if _, err := dbq.New(tx).InsertQueryEvents(ctx, arg); err != nil {
			return err
		}
		_, err := river.JobCompleteTx[*riverpgxv5.Driver](ctx, tx, job)
		return err
	})
}

// lineStart opens every gateway line: dbproxy writes t first. A chunk that
// does not start with it starts inside an earlier chunk's line. Inside a
// line it never occurs: '"' is escaped in strings, and a string ending in
// '{' gives `{"` followed by ',', ':', ']' or '}', never `t":`.
var lineStart = []byte(`{"t":`)

// ownedLines returns the lines chunk a.Chunk owns (Ruling G1): its bytes
// without a leading continuation of an earlier chunk's line, and with an
// unterminated last line completed from the next chunks.
func (w *QuerylogWorker) ownedLines(ctx context.Context, a QuerylogIngestArgs, rec dbq.QuerylogRecordingRow, chunks *chunkReader) ([]byte, error) {
	raw, err := chunks.inflated(ctx, a.Chunk)
	if err != nil {
		return nil, err
	}
	if a.Chunk > 0 && !bytes.HasPrefix(raw, lineStart) {
		i := bytes.IndexByte(raw, '\n')
		if i < 0 {
			return nil, nil // all of it continues an earlier chunk's line
		}
		raw = raw[i+1:]
	}
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		return w.completeLine(ctx, a, rec, chunks, raw)
	}
	return raw, nil
}

// completeLine appends to raw the next chunks up to the first "\n", keeping
// at most maxQuerylogLine bytes of the line. A missing next chunk snoozes the
// job while the recording may still get it: the gateway uploads the rest of a
// long line at recorder close and retries it through server outages. Once the
// recording is finished (final_hash), or the session ended and this chunk came
// 24 h ago (abandoned), the line is lost and dropped (Ruling T4-c).
func (w *QuerylogWorker) completeLine(ctx context.Context, a QuerylogIngestArgs, rec dbq.QuerylogRecordingRow, chunks *chunkReader, raw []byte) ([]byte, error) {
	start := bytes.LastIndexByte(raw, '\n') + 1
	for next := a.Chunk + 1; next < int(rec.Chunks); next++ {
		more, err := chunks.inflated(ctx, next)
		if err != nil {
			return nil, err
		}
		seg, _, found := bytes.Cut(more, []byte("\n"))
		room := max(0, maxQuerylogLine-(len(raw)-start))
		raw = append(raw, seg[:min(len(seg), room)]...)
		if found {
			return append(raw, '\n'), nil
		}
	}
	if rec.FinalHash == nil && !rec.Abandoned {
		return nil, river.JobSnooze(querylogSnooze)
	}
	w.logger.Warn("querylog line lost", "session_id", a.SessionID, "chunk", a.Chunk)
	return raw[:start], nil
}

// inflated returns chunk seq decompressed, at most maxReplayChunk bytes.
func (r *chunkReader) inflated(ctx context.Context, seq int) ([]byte, error) {
	gz, err := r.read(ctx, seq)
	if err != nil {
		return nil, fmt.Errorf("recording store: %w", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, fmt.Errorf("recording chunk %d: %w", seq, err)
	}
	b, err := io.ReadAll(io.LimitReader(zr, maxReplayChunk+1))
	if err == nil && len(b) > maxReplayChunk {
		err = errChunkTooLarge
	}
	return b, err
}
