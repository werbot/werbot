package session

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk/recordings"
)

var (
	errOtherOrg  = errors.New("recordings: object of another organization")
	errNotObject = errors.New("recordings: not an object of a recording")
)

// ModuleStore is the recording store the modules get from Host.Recordings. It
// works for the organization of the context (contextOrg):
//
//   - Retain, LegalHold, LegalHoldOf and LockConfigOf go to the store that the recording of the
//     object lies in, and only for an object of a recording of that organization,
//     at the version of the recording. An own bucket that is removed, replaced or
//     cannot be opened is an error.
//   - LockConfig is that of the store new recordings of the organization go to,
//     and without an organization that of the installation.
//
// A store that is no ObjectLocker answers recordings.ErrLockUnsupported.
func (r *Recordings) ModuleStore() recordings.Store { return moduleStore{r: r} }

type moduleStore struct {
	recordings.Implemented
	r *Recordings
}

// contextOrg is the organization that a module works for: that of the caller or,
// outside a request, that of the job or of Host.WithOrg. uuid.Nil means none; two
// that differ are errOtherOrg.
func contextOrg(ctx context.Context) (uuid.UUID, error) {
	p, signedIn := principal.From(ctx)
	org, named := tenancy.OrgFrom(ctx)
	switch {
	case signedIn && named && p.OrgID != org:
		return uuid.Nil, errOtherOrg
	case signedIn:
		return p.OrgID, nil
	}
	return org, nil
}

// Kind is the kind of the store of the installation, which Stores knows without
// asking the database.
func (s moduleStore) Kind() string {
	kind, _ := s.r.stores.Current(context.Background(), uuid.Nil)
	return kind
}

func (s moduleStore) LockConfig(ctx context.Context) (recordings.LockConfig, error) {
	orgID, err := contextOrg(ctx)
	if err != nil {
		return recordings.LockConfig{}, err
	}
	kind, err := s.r.stores.Current(ctx, orgID)
	if err != nil {
		return recordings.LockConfig{}, err
	}
	ctx, cancel := requestLimit(ctx, kind)
	defer cancel()
	store, err := s.r.stores.For(ctx, orgID, kind, encPlain)
	if err != nil {
		return recordings.LockConfig{}, err
	}
	l, ok := store.(ObjectLocker)
	if !ok {
		return recordings.LockConfig{}, recordings.ErrLockUnsupported
	}
	cfg, err := l.LockConfig(ctx)
	if err == nil && cfg.Enabled {
		cfg.LegalHoldDenied = legalHoldDenied(ctx, l, store.Key(orgID, uuid.New(), 0))
	}
	return cfg, err
}

// legalHoldDenied reports whether l refuses to read the legal hold of an object. key
// names none, so that a bucket without recordings can be asked too: S3 answers that
// it is not there, and AccessDenied only when s3:GetObjectLegalHold or s3:ListBucket
// is missing.
func legalHoldDenied(ctx context.Context, l ObjectLocker, key string) bool {
	_, err := l.LegalHoldOf(ctx, recordings.Object{Key: key})
	coded, ok := errors.AsType[interface {
		error
		ErrorCode() string
	}](err)
	return ok && coded.ErrorCode() == "AccessDenied"
}

func (s moduleStore) LockConfigOf(ctx context.Context, o recordings.Object) (recordings.LockConfig, error) {
	var cfg recordings.LockConfig
	err := s.lock(ctx, o, func(ctx context.Context, l ObjectLocker) (err error) {
		cfg, err = l.LockConfig(ctx)
		return err
	})
	return cfg, err
}

func (s moduleStore) Retain(ctx context.Context, o recordings.Object, mode string, until time.Time) error {
	return s.lock(ctx, o, func(ctx context.Context, l ObjectLocker) error { return l.Retain(ctx, o, mode, until) })
}

func (s moduleStore) LegalHold(ctx context.Context, o recordings.Object, on bool) error {
	sent := false
	err := s.lock(ctx, o, func(ctx context.Context, l ObjectLocker) error {
		sent = true
		return l.LegalHold(ctx, o, on)
	})
	if err != nil && !sent {
		return notSent{err}
	}
	return err
}

// notSent is an error from before the request; it is also recordings.ErrNotSent.
type notSent struct{ error }

func (e notSent) Unwrap() error { return e.error }

func (notSent) Is(target error) bool { return target == recordings.ErrNotSent } //nolint:errorlint // Is itself

func (s moduleStore) LegalHoldOf(ctx context.Context, o recordings.Object) (on bool, err error) {
	err = s.lock(ctx, o, func(ctx context.Context, l ObjectLocker) (err error) {
		on, err = l.LegalHoldOf(ctx, o)
		return err
	})
	return on, err
}

// lock runs fn on the store that the recording of o lies in.
func (s moduleStore) lock(ctx context.Context, o recordings.Object, fn func(context.Context, ObjectLocker) error) error {
	orgID, err := contextOrg(ctx)
	if err != nil {
		return err
	}
	sessionID, file, err := splitKey(orgID, o.Key)
	if err != nil {
		return err
	}
	row, seq, err := s.object(ctx, orgID, sessionID, file)
	if err != nil {
		return err
	}
	ctx, cancel := requestLimit(ctx, row.Store)
	defer cancel()
	store, err := s.r.stores.For(ctx, orgID, row.Store, row.EncVersion)
	if err != nil {
		return err
	}
	isChunk := seq >= 0 && seq < int(row.Chunks) && o == recordings.Object{Key: store.Key(orgID, sessionID, seq), Version: row.ChunkVersion}
	if !isChunk && !isManifest(o, row, store.ManifestKey(orgID, sessionID)) {
		return errNotObject
	}
	l, ok := store.(ObjectLocker)
	if !ok {
		return recordings.ErrLockUnsupported
	}
	return fn(ctx, l)
}

// splitKey takes <prefix><org>/<session>/<file> of orgID apart.
func splitKey(orgID uuid.UUID, key string) (sessionID uuid.UUID, file string, err error) {
	parts := strings.Split(key, "/")
	n := len(parts)
	if n < 3 || orgID == uuid.Nil || parts[n-3] != orgID.String() {
		return uuid.Nil, "", errOtherOrg
	}
	if sessionID, err = uuid.Parse(parts[n-2]); err != nil {
		return uuid.Nil, "", errNotObject
	}
	return sessionID, parts[n-1], nil
}

func isManifest(o recordings.Object, row dbq.RecordingObjectRow, key string) bool {
	return row.ManifestVersion != nil && o == recordings.Object{Key: key, Version: *row.ManifestVersion}
}

// object reads what the recording knows about file; seq is -1 when that does not
// name a chunk.
func (s moduleStore) object(ctx context.Context, orgID, sessionID uuid.UUID, file string) (row dbq.RecordingObjectRow, seq int, err error) {
	number, err := strconv.ParseUint(strings.TrimSuffix(file, ".gz"), 10, 30)
	if seq = int(number); err != nil {
		seq = -1
	}
	err = dbx.InOrg(ctx, s.r.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		row, err = newStore(tx).RecordingObject(ctx, dbq.RecordingObjectParams{Seq: int32(seq), SessionID: sessionID, OrgID: orgID}) //nolint:gosec // G115: at most 30 bits
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNotObject
	}
	return row, seq, err
}

func (s moduleStore) Find(ctx context.Context, orgID uuid.UUID, f recordings.Filter) ([]recordings.Recording, error) {
	return s.r.Find(ctx, orgID, f)
}
