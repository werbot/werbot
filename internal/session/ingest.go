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

	"github.com/werbot/werbot/internal/connector"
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
	pool   *pgxpool.Pool
	store  RecordingStore
	kind   string // recording.store: "fs" | "s3"
	signer *Signer
	jobs   JobInserter // nil: querylog chunks are not ingested into query_event
	locks  *Locks      // nil: no recording.lock
}

// NewRecordings returns Recordings writing chunks to store of kind storeKind;
// jobs enqueues querylog.ingest for each accepted querylog chunk, nil none,
// and recording.lock for each finished recording while locks has hooks
// (locks with hooks need jobs).
func NewRecordings(pool *pgxpool.Pool, store RecordingStore, storeKind string, signer *Signer, jobs JobInserter, locks *Locks) *Recordings {
	return &Recordings{pool: pool, store: store, kind: storeKind, signer: signer, jobs: jobs, locks: locks}
}

// Begin opens the recording of a session whose resource type records its kind
// as querylog, or of an SFTP session, so the recording has its format before
// the first chunk; a repeat is a no-op. Other recordings are asciicast, opened
// by IngestChunk; so is that of a child, whatever its type records. A session
// outside orgID or without its resource is apperr.ErrNotFound.
func (r *Recordings) Begin(ctx context.Context, orgID, sessionID uuid.UUID) error {
	return dbx.InOrg(ctx, r.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		st := newStore(tx)
		s, err := st.SessionResourceType(ctx, dbq.SessionResourceTypeParams{ID: sessionID, OrgID: orgID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("session not found: %w", apperr.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if !logsQueries(s) {
			return nil
		}
		return st.CreateRecording(ctx, dbq.CreateRecordingParams{SessionID: sessionID, OrgID: orgID, Store: r.kind,
			Format: connector.RecordQuerylog})
	})
}

// logsQueries reports whether session s is recorded as querylog: its type
// records its kind, as querylog or, for an SFTP session (an exec of
// connector.SFTPCommand on a type with an sftp action), as the gateway logs
// its operations (Ruling G16). A child never is.
func logsQueries(s dbq.SessionResourceTypeRow) bool {
	t, ok := connector.Lookup(s.Type)
	if s.ParentID != nil || !ok || !t.Records(connector.Kind(s.Kind)) {
		return false
	}
	if t.RecordFormat == connector.RecordQuerylog {
		return true
	}
	_, sftp := t.SFTPAction()
	return sftp && s.Kind == string(connector.KindExec) && s.Command != nil && *s.Command == connector.SFTPCommand
}

// IngestChunk stores chunk seq of a session served by instanceID. A seq that
// was already accepted is apperr.ErrAlreadyExists and keeps the stored object;
// a store failure is apperr.ErrUnavailable and leaves nothing committed.
func (r *Recordings) IngestChunk(ctx context.Context, orgID, instanceID, sessionID uuid.UUID, seq int, hash, gz []byte) error {
	return dbx.InOrg(ctx, r.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		st := newStore(tx)
		if err := checkInstance(ctx, st, orgID, instanceID, sessionID); err != nil {
			return err
		}
		if err := st.CreateRecording(ctx, dbq.CreateRecordingParams{SessionID: sessionID, OrgID: orgID, Store: r.kind,
			Format: connector.RecordAsciicast}); err != nil {
			return err
		}
		rec, err := st.LockRecording(ctx, dbq.LockRecordingParams{SessionID: sessionID, OrgID: orgID})
		if err != nil {
			return err
		}
		switch chunks := int(rec.Chunks); {
		case seq < 0:
			return fmt.Errorf("recording chunk %d: negative seq: %w", seq, apperr.ErrInvalidArgument)
		case seq < chunks:
			return fmt.Errorf("recording chunk %d: %w", seq, apperr.ErrAlreadyExists)
		case rec.FinalHash != nil:
			return fmt.Errorf("recording chunk %d: recording finished: %w", seq, apperr.ErrFailedPrecondition)
		case seq > chunks:
			return fmt.Errorf("recording chunk %d: expected seq %d: %w", seq, chunks, apperr.ErrFailedPrecondition)
		case len(gz) == 0 || len(gz) > MaxChunkGz:
			return fmt.Errorf("recording chunk %d: size %d outside 1..%d: %w", seq, len(gz), MaxChunkGz, apperr.ErrInvalidArgument)
		case !bytes.Equal(hashchain.Next(rec.LastHash, gz), hash):
			return fmt.Errorf("recording chunk %d: hash breaks the chain: %w", seq, apperr.ErrInvalidArgument)
		}
		// ponytail: Put runs inside the row-locked tx, so a slow store holds a pool
		// connection and the recording row lock for its duration (bounded by the
		// gateway's 10 s unary deadline); stage 7a measures it under load.
		version, err := r.store.Put(ctx, orgID, sessionID, seq, gz)
		if err != nil {
			return fmt.Errorf("recording store: %w: %w", apperr.ErrUnavailable, err)
		}
		return r.appendChunk(ctx, tx, st, rec.Format, seq, dbq.AppendRecordingChunkParams{
			Size: int64(len(gz)), LastHash: hash, Version: version, SessionID: sessionID, OrgID: orgID})
	})
}

// appendChunk counts chunk seq on the recording row and, for a querylog
// recording, enqueues its querylog.ingest in the same transaction: a chunk is
// accepted if and only if its job exists.
func (r *Recordings) appendChunk(ctx context.Context, tx pgx.Tx, st Store, format string, seq int, arg dbq.AppendRecordingChunkParams) error {
	if err := st.AppendRecordingChunk(ctx, arg); err != nil {
		return err
	}
	if r.jobs == nil || format != connector.RecordQuerylog {
		return nil
	}
	_, err := r.jobs.InsertTx(ctx, tx, QuerylogIngestArgs{Org: arg.OrgID, SessionID: arg.SessionID, Chunk: seq}, nil)
	return err
}

// FinishRecording checks the gateway's totals against the ingested chain,
// signs the manifest, stores it as the manifest object, audits
// "recording.finish" and, while lock hooks exist, queues recording.lock. A
// repeat with the same final hash is a no-op. Without a signer, or when the
// manifest object cannot be stored, it is apperr.ErrUnavailable and nothing
// is finished: the gateway retries.
func (r *Recordings) FinishRecording(ctx context.Context, orgID, instanceID, sessionID uuid.UUID, chunks int, size int64, finalHash []byte) error {
	if r.signer == nil {
		return fmt.Errorf("recording signer not loaded: %w", apperr.ErrUnavailable)
	}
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
		if rec.FinalHash != nil {
			if bytes.Equal(rec.FinalHash, finalHash) {
				return nil
			}
			return fmt.Errorf("recording finished with another hash: %w", apperr.ErrFailedPrecondition)
		}
		if rec.Chunks == 0 || int(rec.Chunks) != chunks || rec.Bytes != size || !bytes.Equal(rec.LastHash, finalHash) {
			return fmt.Errorf("recording mismatch: server has %d chunks, %d bytes: %w", rec.Chunks, rec.Bytes, apperr.ErrFailedPrecondition)
		}
		return r.seal(ctx, tx, orgID, instanceID, sessionID, NewManifest(sessionID, chunks, size, finalHash), finalHash)
	})
}

// seal stores the signed manifest m as the manifest object, finishes the
// recording row, audits "recording.finish" and, while lock hooks exist,
// queues recording.lock, all in tx.
func (r *Recordings) seal(ctx context.Context, tx pgx.Tx, orgID, instanceID, sessionID uuid.UUID, m Manifest, finalHash []byte) error {
	manifest := m.Canonical()
	sig := r.signer.Sign(manifest)
	version, err := r.store.PutManifest(ctx, orgID, sessionID, r.manifestObject(manifest, sig))
	if err != nil {
		return fmt.Errorf("recording manifest object: %w: %w", apperr.ErrUnavailable, err)
	}
	if err := newStore(tx).FinishRecording(ctx, dbq.FinishRecordingParams{
		FinalHash: finalHash, ManifestSignature: sig, ManifestVersion: &version, SessionID: sessionID, OrgID: orgID}); err != nil {
		return err
	}
	if err := auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &orgID, ActorKind: "gateway", Action: "recording.finish",
		TargetType: "session", TargetID: sessionID.String(),
		Data: map[string]any{"gateway_instance_id": instanceID.String(), "chunks": m.Chunks, "bytes": m.Bytes},
	}); err != nil || !r.locks.Any() {
		return err
	}
	_, err = r.jobs.InsertTx(ctx, tx, RecordingLockArgs{OrgID: orgID, SessionID: sessionID}, nil)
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
func checkInstance(ctx context.Context, st Store, orgID, instanceID, sessionID uuid.UUID) error {
	ok, err := st.SessionOfInstanceExists(ctx, dbq.SessionOfInstanceExistsParams{ID: sessionID, OrgID: orgID, InstanceID: instanceID})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("session of another instance: %w", apperr.ErrPermissionDenied)
	}
	return nil
}
