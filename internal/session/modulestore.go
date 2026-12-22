package session

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk/recordings"
)

// ModuleStore is the recording store the modules get from Host.Recordings:
// Object Lock calls go to a store that is an ObjectLocker, any other
// answers recordings.ErrLockUnsupported.
func (r *Recordings) ModuleStore() recordings.Store { return moduleStore{r: r} }

type moduleStore struct {
	recordings.Implemented
	r *Recordings
}

// Kind is the kind of the store of the installation, which Stores knows without
// asking the database.
func (s moduleStore) Kind() string {
	kind, _ := s.r.stores.Current(context.Background(), uuid.Nil)
	return kind
}

func (s moduleStore) locker(ctx context.Context) (ObjectLocker, error) {
	store, err := s.r.stores.For(ctx, uuid.Nil, s.Kind(), encPlain)
	if err != nil {
		return nil, err
	}
	if l, ok := store.(ObjectLocker); ok {
		return l, nil
	}
	return nil, recordings.ErrLockUnsupported
}

func (s moduleStore) LockConfig(ctx context.Context) (recordings.LockConfig, error) {
	l, err := s.locker(ctx)
	if err != nil {
		return recordings.LockConfig{}, err
	}
	return l.LockConfig(ctx)
}

func (s moduleStore) Retain(ctx context.Context, o recordings.Object, mode string, until time.Time) error {
	l, err := s.locker(ctx)
	if err != nil {
		return err
	}
	return l.Retain(ctx, o, mode, until)
}

func (s moduleStore) LegalHold(ctx context.Context, o recordings.Object, on bool) error {
	l, err := s.locker(ctx)
	if err != nil {
		return err
	}
	return l.LegalHold(ctx, o, on)
}

func (s moduleStore) Find(ctx context.Context, orgID uuid.UUID, f recordings.Filter) ([]recordings.Recording, error) {
	return s.r.Find(ctx, orgID, f)
}
