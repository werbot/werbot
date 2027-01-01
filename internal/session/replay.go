package session

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// maxReplayChunk caps the decompressed bytes served per chunk: a gateway
// writes at most 64 KiB raw per chunk, so only a forged (bomb) chunk reaches it.
const maxReplayChunk = 1 << 20

// errChunkTooLarge is a chunk that decompresses past maxReplayChunk.
var errChunkTooLarge = fmt.Errorf("recording chunk decompresses past %d bytes", maxReplayChunk)

// The replays that one handler runs at once: each copies the whole chain into a
// temporary file.
const (
	maxReplays    = 8 // of recordings in the storage of the installation
	maxOrgReplays = 4 // of them those of one organization
	maxOwnReplays = 4 // of recordings in own buckets
)

// replayPlaces are the places of the replays of one handler. An own bucket that
// answers just in time for each chunk keeps its place for hours, so an organization
// has one place for its own bucket and none of the others wait for it.
// ponytail: maxOwnReplays such buckets still keep the other own buckets out; one
// place for each organization without a common cap if that happens.
type replayPlaces struct{ installation, own *dbx.Places }

func newReplayPlaces() replayPlaces {
	return replayPlaces{installation: dbx.NewPlaces(maxReplays, maxOrgReplays), own: dbx.NewPlaces(maxOwnReplays, 1)}
}

// do runs fn in a place for a recording of orgID in the store kind. Without a free
// one after a short wait it is dbx.ErrNoPlace, and the error of ctx when that ends
// first; fn has not run then.
func (p replayPlaces) do(ctx context.Context, orgID uuid.UUID, kind string, fn func()) error {
	places := p.installation
	if isOwn(kind) {
		places = p.own
	}
	return places.Do(ctx, []uuid.UUID{orgID}, func() error { fn(); return nil })
}

// replayExt maps a replay file extension to the recording format it serves.
var replayExt = map[string]string{".cast": connector.RecordAsciicast, ".querylog": connector.RecordQuerylog}

// replayType is the Content-Type of each recording format.
var replayType = map[string]string{connector.RecordAsciicast: "application/x-asciicast", connector.RecordQuerylog: "application/x-ndjson"}

// replayFile parses "<session_id>.cast" or "<session_id>.querylog" into the
// session id and the recording format; ok is false for any other name.
func replayFile(name string) (id uuid.UUID, format string, ok bool) {
	ext := path.Ext(name)
	format, ok = replayExt[ext]
	id, err := uuid.Parse(strings.TrimSuffix(name, ext))
	return id, format, ok && err == nil
}

// NewReplayHandler serves GET /api/recordings/{session_id}.cast and
// {session_id}.querylog: the recording of a session the principal may see, as
// one asciicast v2 stream or one NDJSON querylog; an extension that is not the
// format of the session's recording is not found.
// A replay that gets no place (replayPlaces) in time gets 503 with Retry-After.
// logger nil is slog.Default().
func NewReplayHandler(svc *Service, rec *Recordings, logger *slog.Logger) http.Handler {
	logger = cmp.Or(logger, slog.Default())
	places := newReplayPlaces()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		p, err := principal.Require(ctx)
		if err != nil {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		s, err := svc.recorded(ctx, p, r.PathValue("file"))
		if err == nil {
			err = places.do(ctx, p.OrgID, s.store, func() { serveReplay(w, r, rec, logger, p, s) })
		}
		switch {
		case errors.Is(err, dbx.ErrNoPlace):
			w.Header().Set("Retry-After", "5")
			http.Error(w, "replay busy, try again", http.StatusServiceUnavailable)
		case err != nil:
			replayError(w, r, logger, err)
		}
	})
}

// serveReplay answers r with the recording of s. The store is
// read once into a temporary file while the chain is checked, so the bytes sent
// are exactly the ones X-Werbot-Recording-Verified speaks for. An unfinished or
// tampered recording is served as far as it goes with the header "false", of a
// sealed one no byte that did not authenticate. X-Werbot-Recording-End-Unknown is
// "true" when the last part may be missing although the chain is whole.
func serveReplay(w http.ResponseWriter, r *http.Request, rec *Recordings, logger *slog.Logger, p principal.Principal, s Summary) {
	ctx, id := r.Context(), s.ID
	tmp, err := replayTemp()
	if err != nil {
		replayError(w, r, logger, err)
		return
	}
	defer func() { _ = tmp.Close() }()
	v, err := rec.copyChain(ctx, p, id, tmp)
	if err == nil && v.Reason == ReasonNoRecording {
		err = fmt.Errorf("session has no recording: %w", apperr.ErrNotFound)
	}
	if err == nil {
		_, err = tmp.Seek(0, io.SeekStart)
	}
	if err != nil {
		replayError(w, r, logger, err)
		return
	}

	h := w.Header()
	h.Set("Content-Type", replayType[replayExt[path.Ext(r.PathValue("file"))]])
	h.Set("Content-Disposition", `attachment; filename="`+id.String()+path.Ext(r.PathValue("file"))+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Werbot-Recording-Verified", strconv.FormatBool(v.Verified))
	h.Set("X-Werbot-Recording-End-Unknown", strconv.FormatBool(s.EndUnknown))
	w.WriteHeader(http.StatusOK)
	cw := &clientWriter{w: w}
	if err := gunzipChunks(cw, tmp); err != nil && cw.err == nil && ctx.Err() == nil {
		logger.WarnContext(ctx, "replay: recording cut short", "session_id", id, "err", err)
	}
}

// replayTemp returns a new file without a name: whatever ends the server, no
// decrypted recording stays on the disk.
func replayTemp() (*os.File, error) {
	f, err := os.CreateTemp("", "werbot-replay-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// RecordedSession returns the session whose recording has the name file, when the
// principal may see it and file has the format of its recording; otherwise
// apperr.ErrNotFound or the lookup error.
func (s *Service) RecordedSession(ctx context.Context, p principal.Principal, file string) (uuid.UUID, error) {
	v, err := s.recorded(ctx, p, file)
	return v.ID, err
}

// recorded is RecordedSession with the whole session.
func (s *Service) recorded(ctx context.Context, p principal.Principal, file string) (Summary, error) {
	id, format, ok := replayFile(file)
	if !ok {
		return Summary{}, fmt.Errorf("no recording has this name: %w", apperr.ErrNotFound)
	}
	v, err := s.GetSession(ctx, p, id)
	if err != nil {
		return Summary{}, err
	}
	if v.RecordFormat != format {
		return Summary{}, fmt.Errorf("session has no %s recording: %w", format, apperr.ErrNotFound)
	}
	return v, nil
}

// gunzipChunks writes the decompressed gzip members of src to w, at most
// maxReplayChunk bytes of each; it stops at the first member over the cap, so
// what was written is a prefix of the recording.
func gunzipChunks(w io.Writer, src io.Reader) error {
	br := bufio.NewReader(src) // Reset must keep reading from the same buffer
	zr, err := gzip.NewReader(br)
	for err == nil {
		zr.Multistream(false)
		var n int64
		if n, err = io.Copy(w, io.LimitReader(zr, maxReplayChunk)); err == nil && n == maxReplayChunk {
			err = endOfMember(zr)
		}
		if err == nil {
			err = zr.Reset(br)
		}
	}
	if errors.Is(err, io.EOF) { // no more members (or none: no chunk could be read)
		return nil
	}
	return err
}

// endOfMember is nil when zr has no byte left in its member (it reads one past
// the cap without serving it), errChunkTooLarge when it has.
func endOfMember(zr io.Reader) error {
	_, err := io.ReadFull(zr, make([]byte, 1))
	switch {
	case err == nil:
		return errChunkTooLarge
	case errors.Is(err, io.EOF):
		return nil
	}
	return err
}

// clientWriter keeps the first write error: the client went away, nothing to log.
type clientWriter struct {
	w   io.Writer
	err error
}

func (c *clientWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if err != nil && c.err == nil {
		c.err = err
	}
	return n, err
}

// replayError answers a failed replay: hidden or absent is 404, a recording
// store outage (apperr.ErrUnavailable) is 503, anything else is 500 and logged
// unless the client went away. A data key that cannot be used is named and was
// logged already.
func replayError(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	keyErr, noKey := errors.AsType[*keyError](err)
	switch {
	case errors.Is(err, apperr.ErrNotFound):
		http.NotFound(w, r)
	case noKey && errors.Is(err, apperr.ErrUnavailable):
		http.Error(w, keyErr.text, http.StatusServiceUnavailable)
	case noKey:
		http.Error(w, keyErr.text, http.StatusInternalServerError)
	case errors.Is(err, apperr.ErrUnavailable):
		http.Error(w, "recording store unavailable, try again later", http.StatusServiceUnavailable)
	default:
		if r.Context().Err() == nil {
			logger.ErrorContext(r.Context(), "replay failed", "path", r.URL.Path, "err", err)
		}
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}
