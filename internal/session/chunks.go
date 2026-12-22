package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
)

// Chunks calls fn with each chunk of a finished recording of orgID in order, as
// the gateway sent it. It ends at the first error: that of fn, a missing chunk
// (fs.ErrNotExist), one that does not open (ErrChunkDamaged), or the data key or
// the store of the recording, as for Verify. After the last chunk it compares
// their hash chain and size with the recording: ErrChain means that fn got other
// chunks than the gateway sent. A recording that is not finished is
// apperr.ErrFailedPrecondition, none apperr.ErrNotFound.
//
// It reads the next readAhead chunks while fn works, and none of them any more
// when it returns.
func (r *Recordings) Chunks(ctx context.Context, orgID, sessionID uuid.UUID, fn func(seq int, gz []byte) error) error {
	rec, err := r.finished(ctx, orgID, sessionID)
	if err != nil {
		return err
	}
	chunks, err := r.reader(ctx, orgID, sessionID, storedChunks{rec.Store, rec.EncVersion, rec.EncKey, rec.ChunkVersions})
	if err != nil {
		return err
	}
	read, stop := chunks.ahead(ctx, int(rec.Chunks))
	defer stop()
	last, size, err := chunks.copy(ctx, int(rec.Chunks), read, &eachChunk{fn: fn})
	if err == nil && (!bytes.Equal(last, rec.FinalHash) || size != rec.Bytes) {
		err = ErrChain
	}
	return err
}

// ErrChain is a recording whose chunks open but are not those that the gateway
// sent.
var ErrChain = errors.New("recording: the chunks are not those of its manifest")

// eachChunk calls fn for each Write; chunkReader.copy makes one for each chunk.
type eachChunk struct {
	fn  func(seq int, gz []byte) error
	seq int
}

func (c *eachChunk) Write(gz []byte) (int, error) {
	if err := c.fn(c.seq, gz); err != nil {
		return 0, err
	}
	c.seq++
	return len(gz), nil
}

// ManifestBody is the manifest object of a finished recording of orgID, made
// from its row: it needs neither the store nor the data key. The errors are those
// of Chunks.
func (r *Recordings) ManifestBody(ctx context.Context, orgID, sessionID uuid.UUID) ([]byte, error) {
	if r.signer == nil {
		return nil, fmt.Errorf("recording signer not loaded: %w", apperr.ErrUnavailable)
	}
	rec, err := r.finished(ctx, orgID, sessionID)
	if err != nil {
		return nil, err
	}
	manifest := NewManifest(sessionID, int(rec.Chunks), rec.Bytes, rec.FinalHash)
	return r.manifestObject(manifest.Canonical(), rec.ManifestSignature), nil
}

func (r *Recordings) finished(ctx context.Context, orgID, sessionID uuid.UUID) (rec dbq.GetRecordingRow, err error) {
	err = dbx.InOrg(ctx, r.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		rec, err = newStore(tx).GetRecording(ctx, dbq.GetRecordingParams{SessionID: sessionID, OrgID: orgID})
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return rec, fmt.Errorf("recording: %w", apperr.ErrNotFound)
	case err == nil && rec.FinalHash == nil:
		return rec, fmt.Errorf("recording is not finished: %w", apperr.ErrFailedPrecondition)
	}
	return rec, err
}
