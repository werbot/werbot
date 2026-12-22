package orglife

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk"
)

// kindOwn begins recording.store of a recording in an own bucket of its
// organization; the place of the bucket follows (StorageSettings.place).
const kindOwn = "org:"

// sealedPrefix stands before the keys of sealed recordings (enc_version 1) in
// the storage of the installation.
const sealedPrefix = "orgs/"

const (
	// uploadPlaces is how many uploads to the own bucket of one organization
	// this replica runs at once: a slow bucket holds no more connections of the
	// shared pool than that.
	uploadPlaces = 4
	// placeWait with an upload (5 s) stays below the 10 s that a gateway gives a call.
	placeWait = 2 * time.Second
)

// Stores gives each recording the storage it lies in, and new ones that of
// their organization: its own bucket (org_storage) or the storage of the
// installation. Settings or a secret that cannot be read are an error, never
// the other storage.
type Stores struct {
	keys        *orgkey.Keys
	install     recstore.Bucket
	installKind string
	ownHTTP     *http.Client
	allowOwn    func(ctx context.Context, orgID uuid.UUID) error

	placeWait, checkWait time.Duration

	// ponytail: no eviction, one entry per organization that records; add an
	// LRU if an installation gets them by the hundred thousand.
	mu  sync.Mutex
	own map[uuid.UUID]*ownBucket
}

// ownBucket is what is kept for the own bucket of one organization.
type ownBucket struct {
	places    chan struct{}
	inUse     bool            // new recordings go to it, or one that goes on in it was here last
	bucket    recstore.Bucket // nil: not made
	updatedAt time.Time       // of the settings bucket was made with
}

// NewStores returns Stores with install, of kind installKind, as the storage of
// the installation. ownHTTP sends the requests to own buckets; it refuses the
// addresses a customer must not reach, so without one NewStores panics.
// allowOwn is nil when the plan of an organization lets new recordings go to
// its own bucket and sdk.ErrLimitReached when it does not.
func NewStores(keys *orgkey.Keys, install recstore.Bucket, installKind string, ownHTTP *http.Client,
	allowOwn func(ctx context.Context, orgID uuid.UUID) error) *Stores {
	if ownHTTP == nil {
		panic("orglife: NewStores without an HTTP client for own buckets")
	}
	return &Stores{keys: keys, install: install, installKind: installKind, ownHTTP: ownHTTP, allowOwn: allowOwn,
		placeWait: placeWait, checkWait: checkWait, own: map[uuid.UUID]*ownBucket{}}
}

// For is Bucket as a store of chunks.
func (s *Stores) For(ctx context.Context, orgID uuid.UUID, kind string, encVersion int16) (recstore.Store, error) {
	b, err := s.Bucket(ctx, orgID, kind, encVersion)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// Bucket is the storage of a recording of orgID with the given store kind and
// encryption version. A kind this server has no storage for is
// apperr.ErrUnavailable: a kind the installation no longer uses, or an own bucket
// that is not the one of the settings in force. So nothing of a recording is
// written, read or deleted in another bucket than the one it began in. The caller
// bounds with ctx how long it waits for an own bucket.
func (s *Stores) Bucket(ctx context.Context, orgID uuid.UUID, kind string, encVersion int16) (recstore.Bucket, error) {
	switch {
	case strings.HasPrefix(kind, kindOwn):
		return s.ownBucket(ctx, orgID, kind)
	case kind != s.installKind:
		return nil, fmt.Errorf("orglife: no recording storage of kind %q: %w", kind, apperr.ErrUnavailable)
	case encVersion == 0:
		return s.install, nil
	}
	return s.install.WithPrefix(sealedPrefix), nil
}

// Current is the kind of storage a new recording of orgID goes to. Without an
// organization it is that of the installation.
func (s *Stores) Current(ctx context.Context, orgID uuid.UUID) (string, error) {
	if orgID == uuid.Nil {
		return s.installKind, nil
	}
	row, err := s.settings(ctx, orgID)
	if err == nil {
		err = s.allowOwn(ctx, orgID)
	}
	switch {
	case errors.Is(err, errNoStorage), errors.Is(err, sdk.ErrLimitReached):
		s.forget(orgID)
		return s.installKind, nil
	case err != nil:
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entry(orgID).inUse = true
	return row.place(), nil
}

// Acquire takes one of the uploadPlaces of orgID, before the transaction of the
// upload, and waits for it no longer than placeWait: then it is
// apperr.ErrUnavailable.
//
// It asks nobody: only an organization whose own bucket this server used last has
// places (Current and Bucket know), any other needs none. So after a start none
// of its uploads takes a place until the first Current or Bucket for it has
// ended: a silent bucket can hold more connections then, once, for as long as a
// request may last. Where a chunk goes never depends on it.
func (s *Stores) Acquire(ctx context.Context, orgID uuid.UUID) (release func(), err error) {
	s.mu.Lock()
	e := s.own[orgID]
	if e == nil || !e.inUse {
		s.mu.Unlock()
		return func() {}, nil
	}
	places := e.places
	s.mu.Unlock()
	select {
	case places <- struct{}{}:
		return sync.OnceFunc(func() { <-places }), nil
	case <-time.After(s.placeWait):
		return nil, fmt.Errorf("orglife: the own bucket of the organization is busy: %w", apperr.ErrUnavailable)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ownBucket is the own bucket of orgID under its prefix, when it is at place. The
// settings are read at each use, so that a change made on another replica counts
// at once, also when its notification was lost; the client is kept while they
// stay the same.
func (s *Stores) ownBucket(ctx context.Context, orgID uuid.UUID, place string) (recstore.Bucket, error) {
	row, err := s.settings(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if row.place() != place {
		return nil, fmt.Errorf("orglife: the own bucket of the recording is not the one that is set: %w", apperr.ErrUnavailable)
	}
	s.mu.Lock()
	e := s.entry(orgID)
	e.inUse = true
	bucket, updatedAt := e.bucket, e.updatedAt
	s.mu.Unlock()
	if bucket != nil && updatedAt.Equal(row.UpdatedAt) {
		return bucket, nil
	}
	secret, err := s.keys.Open(ctx, orgID, row.secret, row.keyID)
	if err != nil {
		return nil, fmt.Errorf("orglife: secret of the own bucket: %w", err)
	}
	own, err := s.open(ctx, row.StorageSettings, string(secret))
	if err != nil {
		return nil, err
	}
	bucket = own.WithPrefix(row.Prefix)
	s.mu.Lock()
	defer s.mu.Unlock()
	e.bucket, e.updatedAt = bucket, row.UpdatedAt
	return bucket, nil
}

// open makes the client of an own bucket, without its prefix.
func (s *Stores) open(ctx context.Context, in StorageSettings, secret string) (*recstore.S3, error) {
	return recstore.NewS3(ctx, config.RecordingsS3{Endpoint: in.Endpoint, Bucket: in.Bucket, Region: in.Region,
		AccessKey: in.AccessKey, SecretKey: secret}, s.ownHTTP, nil)
}

// forget drops the client of the own bucket of orgID, and its secret with it,
// after the settings went or the plan did, and ends the limit of uploads.
func (s *Stores) forget(orgID uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.own[orgID]; e != nil {
		e.bucket, e.inUse = nil, false
	}
}

// entry is what is kept for orgID, new without one. The caller holds mu.
func (s *Stores) entry(orgID uuid.UUID) *ownBucket {
	e := s.own[orgID]
	if e == nil {
		e = &ownBucket{places: make(chan struct{}, uploadPlaces)}
		s.own[orgID] = e
	}
	return e
}
