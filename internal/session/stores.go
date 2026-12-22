package session

import (
	"context"

	"github.com/google/uuid"
)

// Stores gives each recording the store it began in, and new ones the store of
// their organization.
type Stores interface {
	// For is the store of a recording of the organization with the given
	// store kind and encryption version.
	For(ctx context.Context, orgID uuid.UUID, kind string, encVersion int16) (RecordingStore, error)
	// Current is the kind of store a new recording of the organization goes to.
	Current(ctx context.Context, orgID uuid.UUID) (kind string, err error)
	// Acquire takes a place to upload to the own bucket of the organization,
	// before the transaction; release gives it back.
	Acquire(ctx context.Context, orgID uuid.UUID) (release func(), err error)
}

// StaticStores is Stores with one store for everything; Acquire never waits.
func StaticStores(s RecordingStore, kind string) Stores { return staticStores{s, kind} }

type staticStores struct {
	store RecordingStore
	kind  string
}

func (s staticStores) For(context.Context, uuid.UUID, string, int16) (RecordingStore, error) {
	return s.store, nil
}

func (s staticStores) Current(context.Context, uuid.UUID) (string, error) { return s.kind, nil }

func (s staticStores) Acquire(context.Context, uuid.UUID) (func(), error) { return func() {}, nil }
