package orglife

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

const (
	// maxDownloads is how many downloads one organization runs at once on this
	// replica: each holds about 2 MiB and a connection to the storage. There is no
	// total, so that no organization takes the places of another one.
	maxDownloads = 2
	// downloadIdle ends a download whose client takes nothing for that long.
	downloadIdle = 5 * time.Minute
)

// exportDownload is the handler of NewExportDownload.
type exportDownload struct {
	pool   *pgxpool.Pool
	stores *Stores
	fresh  func(context.Context) error
	logger *slog.Logger
	idle   time.Duration // downloadIdle

	mu     sync.Mutex
	active map[uuid.UUID]int // downloads by organization
}

// NewExportDownload serves GET /api/exports/{id}: the archive of a ready export,
// opened, to an owner with a session cookie for which freshMFA is nil. It asks
// freshMFA once for each request, HEAD too, before it looks for the export; a
// download that runs goes on. An export that is unknown, of another
// organization, not ready or expired is 404. org_export.download is committed
// before the first byte. The size is known before, and a failure after the first
// byte ends the connection, so a client can tell a cut file from a whole one.
//
// HEAD answers with the headers alone and is no download. There are no ranges: a
// segment opens only after all segments before it. logger nil is slog.Default().
func NewExportDownload(pool *pgxpool.Pool, stores *Stores, freshMFA func(context.Context) error, logger *slog.Logger) http.Handler {
	return &exportDownload{pool: pool, stores: stores, fresh: freshMFA, logger: cmp.Or(logger, slog.Default()), idle: downloadIdle, active: map[uuid.UUID]int{}}
}

func (d *exportDownload) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := principal.Require(r.Context())
	if err != nil {
		http.Error(w, "unauthenticated", http.StatusUnauthorized)
		return
	}
	if p.AuthMethod != principal.AuthMethodCookie || p.Role != principal.RoleOwner {
		http.Error(w, "only an owner can download an export, in the browser", http.StatusForbidden)
		return
	}
	if err := d.fresh(r.Context()); err != nil {
		http.Error(w, "mfa required: confirm your second factor and download again", http.StatusForbidden)
		return
	}
	x, err := d.find(r.Context(), p.OrgID, r.PathValue("id"))
	if err != nil {
		d.refuse(w, r, err)
		return
	}
	if r.Method == http.MethodHead {
		x.headers(w.Header())
		return
	}
	if !d.enter(p.OrgID) {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many downloads at once, try again", http.StatusServiceUnavailable)
		return
	}
	defer d.leave(p.OrgID)
	d.send(w, r, p, x)
}

// readyExport is the row of an export that can be downloaded.
type readyExport struct {
	ExportArgs
	store, key, keyID string
	bytes             int64
	skipped           int
	createdAt         time.Time
}

// find returns the export with the text id of org, or apperr.ErrNotFound for one
// that cannot be downloaded, whatever the reason.
func (d *exportDownload) find(ctx context.Context, org uuid.UUID, id string) (readyExport, error) {
	x := readyExport{ExportArgs: ExportArgs{Org: org}}
	var err error
	if x.ExportID, err = uuid.Parse(id); err != nil {
		return x, apperr.ErrNotFound
	}
	err = dbx.InOrg(ctx, d.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT store, object_key, enc_key, bytes, skipped_recordings, created_at FROM org_export
			WHERE org_id = $1 AND id = $2 AND status = 'ready' AND expires_at > now()`, org, x.ExportID).
			Scan(&x.store, &x.key, &x.keyID, &x.bytes, &x.skipped, &x.createdAt)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return x, apperr.ErrNotFound
	}
	return x, err
}

// size is the size of the opened archive.
func (x readyExport) size() int64 {
	const sealed = segmentSize + segmentOverhead
	return max(0, x.bytes-(x.bytes+sealed-1)/sealed*segmentOverhead)
}

func (x readyExport) headers(h http.Header) {
	h.Set("Content-Type", "application/gzip")
	h.Set("Content-Disposition", `attachment; filename="werbot-export-`+x.createdAt.UTC().Format(time.DateOnly)+`.tar.gz"`)
	h.Set("Content-Length", strconv.FormatInt(x.size(), 10))
	h.Set("Accept-Ranges", "none")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
}

// send answers with the archive. What is wrong with the key, the storage or the
// first segment gets an error status.
func (d *exportDownload) send(w http.ResponseWriter, r *http.Request, p principal.Principal, x readyExport) {
	ctx := r.Context()
	archive, err := d.open(ctx, x)
	if errors.Is(err, fs.ErrNotExist) { // it may have been replaced and deleted since it was found
		if _, now := d.find(ctx, x.Org, x.ExportID.String()); now != nil {
			err = now
		}
	}
	if err != nil {
		d.refuse(w, r, err)
		return
	}
	defer archive.Close()
	err = dbx.InOrg(ctx, d.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		return auditOwner(ctx, tx, p, x.ExportID, "org_export.download",
			map[string]any{"bytes": x.bytes, "skipped_recordings": x.skipped, "complete": x.skipped == 0})
	})
	if err != nil {
		d.refuse(w, r, err)
		return
	}
	x.headers(w.Header())
	n, err := io.Copy(steadyWriter{w, http.NewResponseController(w), d.idle}, archive)
	if err == nil && n != x.size() {
		err = fmt.Errorf("%w: %d bytes instead of %d", errTruncated, n, x.size())
	}
	if err != nil {
		d.logger.WarnContext(ctx, "organization export: download not finished", "org_id", x.Org, "export_id", x.ExportID, "sent", n, "err", err)
		panic(http.ErrAbortHandler)
	}
}

// open returns the opened archive of x, whose first segment is good. The key is
// compared first: a reader never makes one, and what another key does not open is
// not damaged.
func (d *exportDownload) open(ctx context.Context, x readyExport) (io.ReadCloser, error) {
	aead, keyID, err := d.stores.keys.OpenAEAD(ctx, x.Org, orgkey.PurposeExport, x.ExportID)
	if err != nil {
		return nil, err
	}
	if keyID != x.keyID {
		return nil, fmt.Errorf("orglife: export: the data key was replaced: %w", secretbox.ErrUnknownKey)
	}
	bucket, err := d.stores.Bucket(ctx, x.Org, x.store, 1)
	if err != nil {
		return nil, err
	}
	object, err := bucket.GetObject(ctx, x.key)
	if err != nil {
		return nil, err
	}
	archive := bufio.NewReader(openStream(object, aead, x.ExportID))
	if _, err := archive.Peek(1); err != nil {
		_ = object.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{archive, object}, nil
}

// enter takes one of the places of org; leave gives it back.
func (d *exportDownload) enter(org uuid.UUID) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active[org] == maxDownloads {
		return false
	}
	d.active[org]++
	return true
}

func (d *exportDownload) leave(org uuid.UUID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active[org]--; d.active[org] == 0 {
		delete(d.active, org)
	}
}

// steadyWriter gives the client idle for each write: a download has no total
// limit, but one that nobody reads ends. The server takes the deadline away
// before the next request of the connection.
type steadyWriter struct {
	w    io.Writer
	rc   *http.ResponseController
	idle time.Duration
}

func (s steadyWriter) Write(p []byte) (int, error) {
	_ = s.rc.SetWriteDeadline(time.Now().Add(s.idle))
	return s.w.Write(p)
}

// refuse answers a download that did not begin.
func (d *exportDownload) refuse(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, apperr.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if r.Context().Err() == nil {
		d.logger.ErrorContext(r.Context(), "organization export: download failed", "path", r.URL.Path, "err", withoutRows(err))
	}
	switch {
	case isKeyLost(err):
		http.Error(w, "the data key of this export is lost", http.StatusInternalServerError)
	case errors.Is(err, errDamaged), errors.Is(err, errTruncated), errors.Is(err, fs.ErrNotExist):
		http.Error(w, "the stored export is damaged or missing", http.StatusInternalServerError)
	default:
		http.Error(w, "the export cannot be read now", http.StatusServiceUnavailable)
	}
}
