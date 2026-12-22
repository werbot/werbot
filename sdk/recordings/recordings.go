// Package recordings is the public contract between the core recording store
// and modules that lock recordings (S3 Object Lock) or hold them for legal reasons.
package recordings

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// S3 Object Lock retention modes.
const (
	ModeGovernance = "GOVERNANCE"
	ModeCompliance = "COMPLIANCE"
)

// ErrLockUnsupported is returned when the recording storage cannot lock objects.
var ErrLockUnsupported = errors.New("recordings: storage does not support object lock")

// Object is one stored object of a recording. Version "" means the storage
// keeps no versions (file system, unversioned bucket, records made before versions).
type Object struct {
	Key     string
	Version string
}

// Recording is a finished recording with its stored objects.
type Recording struct {
	OrgID      uuid.UUID
	SessionID  uuid.UUID
	UserID     *uuid.UUID
	ResourceID *uuid.UUID
	Labels     map[string]string
	StartedAt  time.Time
	EndedAt    time.Time
	Objects    []Object
}

// Filter selects recordings by any of the id lists (OR; at least one is not
// empty) whose [StartedAt, EndedAt] intersects (From, To); a zero bound is open.
type Filter struct {
	SessionIDs  []uuid.UUID
	UserIDs     []uuid.UUID
	ResourceIDs []uuid.UUID
	From        time.Time
	To          time.Time
}

// Window is a time range of one organization held by a module; a zero From or
// To is an open bound.
type Window struct {
	OrgID uuid.UUID
	From  time.Time
	To    time.Time
}

// LockConfig is the Object Lock configuration of the recordings bucket.
type LockConfig struct {
	Enabled          bool
	DefaultMode      string
	DefaultRetention time.Duration
}

// LockHook is implemented by modules that lock or hold recordings.
type LockHook interface {
	// OnFinish locks the objects of a finished recording and returns the time
	// they are kept until; zero means no rule matched.
	OnFinish(ctx context.Context, r Recording) (retainUntil time.Time, err error)
	// Held reports whether the recording must be kept; an error keeps it.
	Held(ctx context.Context, r Recording) (bool, error)
	// HoldWindows returns the held time ranges of all organizations.
	// It must return when ctx ends: retention asks it inside a transaction.
	HoldWindows(ctx context.Context) ([]Window, error)
}

// Store is the recording storage the core hands to modules.
type Store interface {
	// Kind is "fs" or "s3".
	Kind() string
	// LockConfig is the Object Lock configuration of the storage that new
	// recordings of the organization of ctx go to; without an organization, of
	// the storage of the installation. A recording may lie in another one: ask
	// LockConfigOf before you lock its objects.
	LockConfig(ctx context.Context) (LockConfig, error)
	// LockConfigOf is the Object Lock configuration of the storage that the
	// recording of o lies in. It checks o as Retain does: an object of another
	// organization or of no recording is an error, and so is one in an own
	// bucket that is removed, replaced by another or cannot be opened. Only
	// ErrLockUnsupported and a configuration that is not Enabled mean that the
	// object cannot be locked.
	LockConfigOf(ctx context.Context, o Object) (LockConfig, error)
	// Retain sets the retention of the object version; mode is ModeGovernance or ModeCompliance.
	Retain(ctx context.Context, o Object, mode string, until time.Time) error
	// LegalHold turns the legal hold of the object version on or off.
	LegalHold(ctx context.Context, o Object, on bool) error
	// Find returns the finished recordings of the organization that match f.
	Find(ctx context.Context, orgID uuid.UUID, f Filter) ([]Recording, error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
