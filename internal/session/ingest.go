package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/session/dbq"
)

// MaxChunkGz caps a compressed chunk: 64 KiB of raw output plus gzip overhead.
const MaxChunkGz = 128 << 10

// Recordings ingests the chunks of session recordings and signs finished ones.
type Recordings struct {
	chunkAccess
	pool   *pgxpool.Pool
	signer *Signer
	jobs   JobInserter // nil: querylog chunks are not ingested into query_event
	locks  *Locks      // nil: no recording.lock
}

// NewRecordings returns Recordings that write chunks to stores, sealed with
// keys; jobs enqueues querylog.ingest for each accepted querylog chunk, nil
// none, and recording.lock for each finished recording while locks has hooks
// (locks with hooks need jobs).
func NewRecordings(pool *pgxpool.Pool, stores Stores, keys *orgkey.Keys, signer *Signer, jobs JobInserter, locks *Locks) *Recordings {
	return &Recordings{chunkAccess: chunkAccess{stores, keys}, pool: pool, signer: signer, jobs: jobs, locks: locks}
}

// IngestChunk stores chunk seq of a session served by instanceID, sealed with
// the data key that the recording began with, unless a server before 1.3 began
// it. A seq that was already accepted is apperr.ErrAlreadyExists and keeps the
// stored object. Any other failure leaves nothing committed, and the gateway
// keeps the chunk and tries again: apperr.ErrResourceExhausted is one of the data
// key or of the own bucket of the organization, on which the gateway goes on with
// its other sessions; apperr.ErrUnavailable is one of the database or of the
// storage of the installation. The hash chain is that of the chunks as sent.
func (r *Recordings) IngestChunk(ctx context.Context, orgID, instanceID, sessionID uuid.UUID, seq int, hash, gz []byte) error {
	release, err := r.stores.Acquire(ctx, orgID)
	if err != nil {
		return writing.storesFailure(ctx, orgID, err)
	}
	defer release()
	// Asked before the transaction, which would wait for it. A failure counts only
	// where the key is used: a plain recording needs none.
	var first beginning
	if seq == 0 {
		first = r.begin(ctx, orgID, sessionID, connector.RecordAsciicast)
	} else {
		first.key = r.key(ctx, orgID, sessionID)
	}
	return dbx.InOrg(ctx, r.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		st := newStore(tx)
		if err := checkInstance(ctx, st, orgID, instanceID, sessionID); err != nil {
			return err
		}
		rec, err := lockForChunk(ctx, st, orgID, sessionID, seq, first)
		if err != nil {
			return err
		}
		if err := checkChunk(rec, seq, hash, gz); err != nil {
			return err
		}
		obj := gz
		if rec.EncVersion != encPlain {
			aead, err := first.key.of(rec.EncKey)
			if err != nil {
				return writing.keyFailure(ctx, orgID, err)
			}
			obj = sealChunk(aead, orgID, sessionID, seq, gz)
		}
		// ponytail: Put runs inside the row-locked tx, so a slow store holds a pool
		// connection and the recording row lock for its duration (bounded by the
		// gateway's 10 s unary deadline, an own bucket by Acquire and
		// requestLimit); stage 7a measures it under load.
		version, err := r.upload(ctx, orgID, rec, func(ctx context.Context, store RecordingStore) (string, error) {
			return store.Put(ctx, orgID, sessionID, seq, obj)
		})
		if err != nil {
			return err
		}
		return r.appendChunk(ctx, tx, st, rec, seq, dbq.AppendRecordingChunkParams{
			Size: int64(len(gz)), LastHash: hash, Version: version, SessionID: sessionID, OrgID: orgID})
	})
}

// lockForChunk returns the locked recording row of chunk seq. Chunk 0 creates
// it as first says unless it exists; without a row, first.err is the error. A
// later chunk without a row gets the zero row, which expects chunk 0.
func lockForChunk(ctx context.Context, st *dbq.Queries, orgID, sessionID uuid.UUID, seq int, first beginning) (rec dbq.LockRecordingRow, err error) {
	if seq == 0 && first.err == nil {
		if err := st.CreateRecording(ctx, first.row); err != nil {
			return rec, err
		}
	}
	rec, err = st.LockRecording(ctx, dbq.LockRecordingParams{SessionID: sessionID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return dbq.LockRecordingRow{}, first.err
	}
	return rec, err
}

// errDeleting refuses what comes for a recording while recording.retention deletes it.
// The gateway keeps it and tries again: in the end the recording is gone, or it stays.
var errDeleting = fmt.Errorf("the recording is being deleted: %w", apperr.ErrResourceExhausted)

// checkChunk is nil when gz with the chain hash hash is the next chunk of rec.
func checkChunk(rec dbq.LockRecordingRow, seq int, hash, gz []byte) error {
	switch chunks := int(rec.Chunks); {
	case seq < 0:
		return fmt.Errorf("recording chunk %d: negative seq: %w", seq, apperr.ErrInvalidArgument)
	case seq < chunks:
		return fmt.Errorf("recording chunk %d: %w", seq, apperr.ErrAlreadyExists)
	case rec.Deleting:
		return fmt.Errorf("recording chunk %d: %w", seq, errDeleting)
	case rec.FinalHash != nil:
		return fmt.Errorf("recording chunk %d: recording finished: %w", seq, apperr.ErrFailedPrecondition)
	case seq > chunks:
		return fmt.Errorf("recording chunk %d: expected seq %d: %w", seq, chunks, apperr.ErrFailedPrecondition)
	case len(gz) == 0 || len(gz) > MaxChunkGz:
		return fmt.Errorf("recording chunk %d: size %d outside 1..%d: %w", seq, len(gz), MaxChunkGz, apperr.ErrInvalidArgument)
	case !bytes.Equal(hashchain.Next(rec.LastHash, gz), hash):
		return fmt.Errorf("recording chunk %d: hash breaks the chain: %w", seq, apperr.ErrInvalidArgument)
	}
	return nil
}

// upload runs put on the store that recording rec began in.
func (r *Recordings) upload(ctx context.Context, orgID uuid.UUID, rec dbq.LockRecordingRow, put func(context.Context, RecordingStore) (string, error)) (version string, err error) {
	ctx, cancel := requestLimit(ctx, rec.Store)
	defer cancel()
	store, err := r.stores.For(ctx, orgID, rec.Store, rec.EncVersion)
	if err != nil {
		return "", writing.storesFailure(ctx, orgID, err)
	}
	if version, err = put(ctx, store); err != nil {
		return "", writing.requestFailure(ctx, orgID, rec.Store, err)
	}
	return version, nil
}

// appendChunk counts chunk seq on the recording row rec and, for a querylog
// recording, enqueues its querylog.ingest in the same transaction: a chunk is
// accepted if and only if its job exists.
func (r *Recordings) appendChunk(ctx context.Context, tx pgx.Tx, st *dbq.Queries, rec dbq.LockRecordingRow, seq int, arg dbq.AppendRecordingChunkParams) error {
	if err := st.AppendRecordingChunk(ctx, arg); err != nil {
		return err
	}
	if r.jobs == nil || rec.Format != connector.RecordQuerylog {
		return nil
	}
	_, err := r.jobs.InsertTx(ctx, tx, QuerylogIngestArgs{Org: arg.OrgID, SessionID: arg.SessionID, Chunk: seq},
		&river.InsertOpts{Queue: querylogQueue(rec.Store)})
	return err
}

// FinishRecording checks the gateway's totals against the ingested chain,
// signs the manifest, stores it as the manifest object, audits
// "recording.finish" and, while lock hooks exist, queues recording.lock. A
// repeat with the same final hash is a no-op. Without a signer it is
// apperr.ErrUnavailable, and a manifest object that cannot be stored is an error
// as in IngestChunk; then nothing is finished: the gateway retries.
func (r *Recordings) FinishRecording(ctx context.Context, orgID, instanceID, sessionID uuid.UUID, chunks int, size int64, finalHash []byte) error {
	if r.signer == nil {
		return fmt.Errorf("recording signer not loaded: %w", apperr.ErrUnavailable)
	}
	release, err := r.stores.Acquire(ctx, orgID)
	if err != nil {
		return writing.storesFailure(ctx, orgID, err)
	}
	defer release()
	return dbx.InOrg(ctx, r.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		st := newStore(tx)
		if err := checkInstance(ctx, st, orgID, instanceID, sessionID); err != nil {
			return err
		}
		rec, err := st.LockRecording(ctx, dbq.LockRecordingParams{SessionID: sessionID, OrgID: orgID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("recording has no chunks: %w", apperr.ErrFailedPrecondition)
		}
		if err != nil {
			return err
		}
		if done, err := checkTotals(rec, chunks, size, finalHash); err != nil || done {
			return err
		}
		return r.seal(ctx, tx, orgID, instanceID, sessionID, NewManifest(sessionID, chunks, size, finalHash), rec)
	})
}

// checkTotals compares the totals of the gateway with rec; done means that rec
// was finished with them before.
func checkTotals(rec dbq.LockRecordingRow, chunks int, size int64, finalHash []byte) (done bool, err error) {
	switch {
	case rec.FinalHash != nil && bytes.Equal(rec.FinalHash, finalHash):
		return true, nil
	case rec.FinalHash != nil:
		return false, fmt.Errorf("recording finished with another hash: %w", apperr.ErrFailedPrecondition)
	case rec.Deleting:
		return false, errDeleting
	case rec.Chunks == 0 || int(rec.Chunks) != chunks || rec.Bytes != size || !bytes.Equal(rec.LastHash, finalHash):
		return false, fmt.Errorf("recording mismatch: server has %d chunks, %d bytes: %w", rec.Chunks, rec.Bytes, apperr.ErrFailedPrecondition)
	}
	return false, nil
}

// seal stores the signed manifest m as the manifest object, which stays plain,
// finishes the recording row rec, audits "recording.finish" and, while lock hooks exist,
// queues recording.lock, all in tx.
func (r *Recordings) seal(ctx context.Context, tx pgx.Tx, orgID, instanceID, sessionID uuid.UUID, m Manifest, rec dbq.LockRecordingRow) error {
	manifest := m.Canonical()
	sig := r.signer.Sign(manifest)
	version, err := r.upload(ctx, orgID, rec, func(ctx context.Context, store RecordingStore) (string, error) {
		return store.PutManifest(ctx, orgID, sessionID, r.manifestObject(manifest, sig))
	})
	if err != nil {
		return fmt.Errorf("recording manifest object: %w", err)
	}
	if err := newStore(tx).FinishRecording(ctx, dbq.FinishRecordingParams{
		FinalHash: rec.LastHash, ManifestSignature: sig, ManifestVersion: &version, SessionID: sessionID, OrgID: orgID}); err != nil {
		return err
	}
	if err := auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &orgID, ActorKind: "gateway", Action: "recording.finish",
		TargetType: "session", TargetID: sessionID.String(),
		Data: map[string]any{"gateway_instance_id": instanceID.String(), "chunks": m.Chunks, "bytes": m.Bytes},
	}); err != nil || !r.locks.Any() {
		return err
	}
	_, err = r.jobs.InsertTx(ctx, tx, RecordingLockArgs{OrgID: orgID, SessionID: sessionID},
		&river.InsertOpts{Queue: lockQueue(rec.Store)})
	return err
}

// manifestObject is the stored manifest: verifiable on its own with the
// public key it carries, which must match the server's recording key.
func (r *Recordings) manifestObject(manifest, sig []byte) []byte {
	b, _ := json.Marshal(struct { // bytes and the canonical manifest: cannot fail
		Version   int             `json:"version"`
		Manifest  json.RawMessage `json:"manifest"`
		Signature []byte          `json:"signature"`
		PublicKey []byte          `json:"public_key"`
	}{1, manifest, sig, r.signer.PublicKey()})
	return b
}

// checkInstance denies access to a session not served by instanceID of orgID.
func checkInstance(ctx context.Context, st *dbq.Queries, orgID, instanceID, sessionID uuid.UUID) error {
	ok, err := st.SessionOfInstanceExists(ctx, dbq.SessionOfInstanceExistsParams{ID: sessionID, OrgID: orgID, InstanceID: instanceID})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("session of another instance: %w", apperr.ErrPermissionDenied)
	}
	return nil
}
