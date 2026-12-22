package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/dbq"
)

// Verification is the outcome of checking a recording; Reason is empty when Verified.
type Verification struct {
	Verified bool
	Reason   string
}

// Reasons a recording fails verification.
const (
	ReasonNoRecording      = "no_recording"
	ReasonNotFinished      = "not_finished"
	ReasonSignatureInvalid = "signature_invalid"
	ReasonChunkMissing     = "chunk_missing"
	ReasonChainMismatch    = "chain_mismatch"
)

// Verify re-reads every chunk from the store and checks the hash chain, the
// totals and the manifest signature. Tampering is a Verification, not an error;
// an error means the database, the store or the data key of the organization
// failed. p is the caller, who may see the session.
func (r *Recordings) Verify(ctx context.Context, p principal.Principal, sessionID uuid.UUID) (Verification, error) {
	return r.copyChain(ctx, p, sessionID, io.Discard)
}

// copyChain verifies like Verify and writes the compressed chunks to w in order,
// stopping at the first that is missing or does not open. The chain is recomputed
// from store objects and recording.chunks; last_hash is ingest state and takes no
// part.
func (r *Recordings) copyChain(ctx context.Context, p principal.Principal, sessionID uuid.UUID, w io.Writer) (Verification, error) {
	orgID := p.OrgID
	var rec dbq.GetRecordingRow
	err := dbx.InOrg(ctx, r.pool, orgID, p.UserID, func(tx pgx.Tx) (err error) {
		rec, err = newStore(tx).GetRecording(ctx, dbq.GetRecordingParams{SessionID: sessionID, OrgID: orgID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Verification{Reason: ReasonNoRecording}, nil
	}
	if err != nil {
		return Verification{}, err
	}
	chunks, err := r.reader(ctx, orgID, sessionID, storedChunks{rec.Store, rec.EncVersion, rec.EncKey, rec.ChunkVersions})
	if err != nil {
		return Verification{}, err
	}
	last, size, err := chunks.copy(ctx, int(rec.Chunks), chunks.read, w)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Verification{Reason: ReasonChunkMissing}, nil
	case errors.Is(err, ErrChunkDamaged):
		return Verification{Reason: ReasonChainMismatch}, nil
	case err != nil:
		return Verification{}, err
	}
	return r.judge(sessionID, rec, last, size)
}

// judge compares the chain hash last and the size of the chunks read with the
// signed manifest of rec.
func (r *Recordings) judge(sessionID uuid.UUID, rec dbq.GetRecordingRow, last []byte, size int64) (Verification, error) {
	switch {
	case rec.FinalHash == nil:
		return Verification{Reason: ReasonNotFinished}, nil
	case r.signer == nil:
		return Verification{}, fmt.Errorf("recording signer not loaded: %w", apperr.ErrUnavailable)
	case !r.signer.Verify(NewManifest(sessionID, int(rec.Chunks), rec.Bytes, rec.FinalHash).Canonical(), rec.ManifestSignature):
		return Verification{Reason: ReasonSignatureInvalid}, nil
	case !bytes.Equal(last, rec.FinalHash) || size != rec.Bytes:
		return Verification{Reason: ReasonChainMismatch}, nil
	}
	return Verification{Verified: true}, nil
}

// copy writes the first n chunks to w and returns their chain hash and size. It
// gets each from read, in order.
func (r *chunkReader) copy(ctx context.Context, n int, read chunkRead, w io.Writer) (last []byte, size int64, err error) {
	last = hashchain.Genesis()
	for seq := range n {
		gz, err := read(ctx, seq)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrChunkDamaged) {
			return nil, 0, err
		}
		if err != nil {
			return nil, 0, reading.requestFailure(ctx, r.orgID, r.kind, err)
		}
		if _, err := w.Write(gz); err != nil {
			return nil, 0, err
		}
		last, size = hashchain.Next(last, gz), size+int64(len(gz))
	}
	return last, size, nil
}
