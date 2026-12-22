package session

import (
	"context"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// encPlain is recording.enc_version of a recording that a server before 1.3
// began: its chunks are stored as the gateway sent them, to its end. The chunks
// of any other are sealed with the data key of the organization.
const encPlain = 0

// chunkOverhead is what sealing adds to a chunk: nonce(12) and tag(16).
const chunkOverhead = 28

// storeOrg starts recording.store of a recording in an own bucket of its
// organization; the hash after it names the place.
const storeOrg = "org:"

// ownRequestLimit bounds a request to the own bucket of an organization, with
// its body. An upload holds a shared connection and the lock of the recording
// row, so its limit counts from the settings of the bucket on.
const ownRequestLimit = 5 * time.Second

// requestLimit is the context of the work on one object in a store of kind.
func requestLimit(ctx context.Context, kind string) (context.Context, context.CancelFunc) {
	if !strings.HasPrefix(kind, storeOrg) {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, ownRequestLimit)
}

// errChunkDamaged is a sealed chunk that is not the one stored at its place.
var errChunkDamaged = errors.New("chunk does not open")

// chunkAAD binds a sealed chunk to its place: organization, session, number.
func chunkAAD(orgID, sessionID uuid.UUID, seq int) []byte {
	return fmt.Appendf(nil, "%s|%s|%d", orgID, sessionID, seq)
}

// sealChunk is the object of chunk seq: nonce(12) || sealed.
func sealChunk(a cipher.AEAD, orgID, sessionID uuid.UUID, seq int, gz []byte) []byte {
	return a.Seal(nil, nil, gz, chunkAAD(orgID, sessionID, seq)) //nolint:gosec // G407: the AEAD of orgkey makes a random nonce itself
}

func openChunk(a cipher.AEAD, orgID, sessionID uuid.UUID, seq int, obj []byte) ([]byte, error) {
	gz, err := a.Open(nil, nil, obj, chunkAAD(orgID, sessionID, seq))
	if err != nil {
		return nil, fmt.Errorf("recording chunk %d: %w", seq, errChunkDamaged)
	}
	return gz, nil
}

// chunkAccess is what reading and writing chunks needs.
type chunkAccess struct {
	stores Stores
	keys   *orgkey.Keys
}

// chunkKey is the key of one recording, derived from the data key id that this
// server has for the organization, or why there is none.
type chunkKey struct {
	aead cipher.AEAD
	id   string
	err  error
}

// key returns the chunkKey of a recording. It creates no data key.
func (c chunkAccess) key(ctx context.Context, orgID, sessionID uuid.UUID) (k chunkKey) {
	k.aead, k.id, k.err = c.keys.OpenAEAD(ctx, orgID, orgkey.PurposeRecording, sessionID)
	return k
}

// of returns the AEAD of a recording whose row names encKey as its data key. The
// organization can have another one: its key was lost, and a new one was made.
func (k chunkKey) of(encKey *string) (cipher.AEAD, error) {
	if k.err != nil {
		return nil, k.err
	}
	var sealedWith string
	if encKey != nil {
		sealedWith = *encKey
	}
	if sealedWith != k.id {
		return nil, fmt.Errorf("data key %q of the recording is not %q of the organization: %w", sealedWith, k.id, secretbox.ErrUnknownKey)
	}
	return k.aead, nil
}

// storedChunks are the columns of a recording that say how to read its chunks.
type storedChunks struct {
	store      string
	encVersion int16
	encKey     *string
	versions   []string
}

// chunkReader reads the chunks of one recording as the gateway sent them.
type chunkReader struct {
	store            RecordingStore
	kind             string
	aead             cipher.AEAD // nil: plain chunks
	orgID, sessionID uuid.UUID
	versions         []string
}

// reader returns the reader of a recording. A data key that is missing, cannot
// be used or is not the one of the recording is a keyError, never a verdict on
// the recording. The key comes first: an own bucket cannot be opened without it.
func (c chunkAccess) reader(ctx context.Context, orgID, sessionID uuid.UUID, rec storedChunks) (r *chunkReader, err error) {
	r = &chunkReader{kind: rec.store, orgID: orgID, sessionID: sessionID, versions: rec.versions}
	if rec.encVersion != encPlain {
		if r.aead, err = c.key(ctx, orgID, sessionID).of(rec.encKey); err != nil {
			return nil, reading.keyFailure(ctx, orgID, err)
		}
	}
	if r.store, err = c.stores.For(ctx, orgID, rec.store, rec.encVersion); err != nil {
		return nil, reading.storesFailure(ctx, orgID, err)
	}
	return r, nil
}

// read returns chunk seq. A missing one is fs.ErrNotExist, one that does not
// open errChunkDamaged; any other error is one of the store.
func (r *chunkReader) read(ctx context.Context, seq int) ([]byte, error) {
	ctx, cancel := requestLimit(ctx, r.kind)
	defer cancel()
	rc, err := r.store.Get(ctx, r.orgID, r.sessionID, seq, chunkVersion(r.versions, seq))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	obj, err := io.ReadAll(io.LimitReader(rc, MaxChunkGz+chunkOverhead+1))
	if err != nil || r.aead == nil {
		return obj, err
	}
	return openChunk(r.aead, r.orgID, r.sessionID, seq, obj)
}
