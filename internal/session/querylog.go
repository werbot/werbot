package session

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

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

// InsertOpts runs the job in the export queue, once per chunk, until it succeeds.
func (QuerylogIngestArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueExport, MaxAttempts: math.MaxInt16, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

// QuerylogWorker writes the lines of a querylog chunk to query_event.
type QuerylogWorker struct {
	river.WorkerDefaults[QuerylogIngestArgs]
	pool   *pgxpool.Pool
	store  RecordingStore
	logger *slog.Logger
}

// NewQuerylogWorker returns the querylog.ingest worker.
func NewQuerylogWorker(pool *pgxpool.Pool, store RecordingStore, logger *slog.Logger) *QuerylogWorker {
	return &QuerylogWorker{pool: pool, store: store, logger: logger}
}

// Work reads the recording row in one short transaction, the store outside
// any, then inserts the rows and completes the job in one transaction, so a
// retry never inserts a line twice (Ruling G12). A recording that is gone
// (retention) leaves nothing to do.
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
	raw, err := w.ownedLines(ctx, a, rec)
	if err != nil {
		return err
	}
	rows, skipped := parseQuerylogChunk(raw, rec.StartedAt)
	if skipped > 0 {
		w.logger.Warn("querylog lines skipped", "session_id", a.SessionID, "chunk", a.Chunk, "skipped", skipped)
	}
	for i := range rows {
		rows[i].OrgID, rows[i].SessionID = a.Org, a.SessionID
	}
	return dbx.InOrg(ctx, w.pool, a.Org, uuid.Nil, func(tx pgx.Tx) error {
		if _, err := dbq.New(tx).InsertQueryEvents(ctx, rows); err != nil {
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
func (w *QuerylogWorker) ownedLines(ctx context.Context, a QuerylogIngestArgs, rec dbq.QuerylogRecordingRow) ([]byte, error) {
	raw, err := w.chunk(ctx, a, rec, a.Chunk)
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
		return w.completeLine(ctx, a, rec, raw)
	}
	return raw, nil
}

// completeLine appends to raw the next chunks up to the first "\n", keeping
// at most maxQuerylogLine bytes of the line. A missing next chunk snoozes the
// job while the recording may still get it: the gateway uploads the rest of a
// long line at recorder close and retries it through server outages. Once the
// recording is finished (final_hash) or the session ended 24 h ago
// (abandoned), the line is lost and dropped (Ruling T4-c).
func (w *QuerylogWorker) completeLine(ctx context.Context, a QuerylogIngestArgs, rec dbq.QuerylogRecordingRow, raw []byte) ([]byte, error) {
	start := bytes.LastIndexByte(raw, '\n') + 1
	for next := a.Chunk + 1; next < int(rec.Chunks); next++ {
		more, err := w.chunk(ctx, a, rec, next)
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

// chunk returns chunk seq at its stored version decompressed, at most maxReplayChunk bytes.
func (w *QuerylogWorker) chunk(ctx context.Context, a QuerylogIngestArgs, rec dbq.QuerylogRecordingRow, seq int) ([]byte, error) {
	rc, err := w.store.Get(ctx, a.Org, a.SessionID, seq, chunkVersion(rec.ChunkVersions, seq))
	if err != nil {
		return nil, fmt.Errorf("recording store: %w", err)
	}
	defer rc.Close()
	zr, err := gzip.NewReader(rc)
	if err != nil {
		return nil, fmt.Errorf("recording chunk %d: %w", seq, err)
	}
	b, err := io.ReadAll(io.LimitReader(zr, maxReplayChunk+1))
	if err == nil && len(b) > maxReplayChunk {
		err = errChunkTooLarge
	}
	return b, err
}

// querylogLine is the part of a querylog line query_event keeps (D §4.4).
type querylogLine struct {
	T          float64  `json:"t"` // seconds since the session start
	Kind       string   `json:"kind"`
	SQL        string   `json:"sql"`
	Command    string   `json:"command"`
	DB         string   `json:"db"`
	Classes    []string `json:"classes"`
	Tables     []string `json:"tables"`
	Decision   string   `json:"decision"`
	Rows       int64    `json:"rows"`
	DurationUS int64    `json:"duration_us"`
	Error      string   `json:"error"`
}

// maxLineSeconds keeps t inside time.Duration.
var maxLineSeconds = time.Duration(math.MaxInt64).Seconds()

// decodeLine decodes the fields of line in order until the first one that
// does not decode: all of a whole line, the leading ones of a head cut at
// maxQuerylogLine (a cut value is left out). A value that ends the input is
// cut: a whole line closes with '}', and a number cut at the end still
// decodes. whole reports that every field decoded up to the closing brace.
func decodeLine(line []byte) (l querylogLine, whole bool) {
	fields := map[string]any{"t": &l.T, "kind": &l.Kind, "sql": &l.SQL, "command": &l.Command, "db": &l.DB,
		"classes": &l.Classes, "tables": &l.Tables, "decision": &l.Decision, "rows": &l.Rows,
		"duration_us": &l.DurationUS, "error": &l.Error}
	d := json.NewDecoder(bytes.NewReader(line))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return querylogLine{}, false
	}
	for d.More() {
		key, err := d.Token()
		var v json.RawMessage
		if err != nil || d.Decode(&v) != nil || d.InputOffset() >= int64(len(line)) {
			return l, false
		}
		if dst, ok := fields[fmt.Sprint(key)]; ok && json.Unmarshal(v, dst) != nil {
			return l, false
		}
	}
	tok, err := d.Token()
	return l, err == nil && tok == json.Delim('}')
}

// truncatedError is the error of a row from a cut line: e, if any, then lineTruncated.
func truncatedError(e string) string {
	if e == "" {
		return lineTruncated
	}
	return e + "; " + lineTruncated
}

// parseQuerylogChunk returns a row per line of raw, the session started at
// startedAt; a line without a kind (not JSON or none decoded) or with a t out
// of range is skipped and counted, a line that does not decode whole gets
// lineTruncated in error. OrgID and SessionID are left for the caller.
func parseQuerylogChunk(raw []byte, startedAt time.Time) (rows []dbq.InsertQueryEventsParams, skipped int) {
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		l, whole := decodeLine(line)
		kind := ""
		if math.Abs(l.T) < maxLineSeconds {
			kind = pgText(l.Kind)
		}
		if kind == "" {
			skipped++
			continue
		}
		if !whole {
			l.Error = truncatedError(l.Error)
		}
		text := pgText(cmp.Or(l.SQL, l.Command))
		rows = append(rows, dbq.InsertQueryEventsParams{
			T: startedAt.Add(time.Duration(l.T * float64(time.Second))), Kind: kind,
			Text: strings.ToValidUTF8(text[:min(len(text), MaxQueryText)], ""), Db: pgText(l.DB),
			Classes: pgTexts(l.Classes), Tables: pgTexts(l.Tables), Decision: pgText(l.Decision),
			Rows: l.Rows, DurationUs: l.DurationUS, Error: pgText(l.Error),
		})
	}
	return rows, skipped
}

// pgText is s without NUL, which Postgres text refuses: a line holding one
// must not fail its chunk's job forever. Decoded JSON is valid UTF-8.
func pgText(s string) string { return strings.ReplaceAll(s, "\x00", "") }

// pgTexts is pgText of each of ss, never nil (the array columns are NOT NULL).
func pgTexts(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = pgText(s)
	}
	return out
}
