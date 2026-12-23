package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk/recordings"
)

// ChunkKey is the object key of chunk seq, shared by the FS and S3 stores.
func ChunkKey(orgID, sessionID uuid.UUID, seq int) string {
	return fmt.Sprintf("%s/%s/%08d.gz", orgID, sessionID, seq)
}

// ManifestKey is the object key of the signed manifest of a finished recording.
func ManifestKey(orgID, sessionID uuid.UUID) string {
	return fmt.Sprintf("%s/%s/manifest.json", orgID, sessionID)
}

// ErrRefused is an object that the store answered not to delete: a lock keeps it,
// or the access key may not delete it.
var ErrRefused = errors.New("deletion refused")

// RecordingStore persists gzip-compressed recording chunks and the signed manifest.
// Version "" means the store keeps no object versions.
type RecordingStore interface {
	// Key is the object key of chunk seq: the prefix of the store, then <org>/<session>/<seq>.gz.
	Key(orgID, sessionID uuid.UUID, seq int) string
	// ManifestKey is the object key of the signed manifest, like Key.
	ManifestKey(orgID, sessionID uuid.UUID) string
	// Put stores chunk seq and returns its object version; a repeated Put of
	// the same seq overwrites it (or adds a version).
	Put(ctx context.Context, orgID, sessionID uuid.UUID, seq int, gz []byte) (version string, err error)
	// Get opens chunk seq at version ("" reads the latest); a missing object
	// returns an error wrapping fs.ErrNotExist.
	Get(ctx context.Context, orgID, sessionID uuid.UUID, seq int, version string) (io.ReadCloser, error)
	// PutManifest stores the manifest object and returns its version.
	PutManifest(ctx context.Context, orgID, sessionID uuid.UUID, body []byte) (version string, err error)
	// Delete removes the objects of the session: exact versions where Version
	// is set, by key otherwise. No objects or none left returns nil, an object
	// that the store keeps ErrRefused.
	Delete(ctx context.Context, orgID, sessionID uuid.UUID, objects []recordings.Object) error
}

// ObjectLocker is implemented by stores that support S3 Object Lock.
type ObjectLocker interface {
	LockConfig(ctx context.Context) (recordings.LockConfig, error)
	// Retain sets the retention of the object version; mode is
	// recordings.ModeGovernance or recordings.ModeCompliance.
	Retain(ctx context.Context, o recordings.Object, mode string, until time.Time) error
	LegalHold(ctx context.Context, o recordings.Object, on bool) error
	LegalHoldOf(ctx context.Context, o recordings.Object) (on bool, err error)
}
