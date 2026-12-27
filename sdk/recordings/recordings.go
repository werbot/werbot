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

// ErrNotSent is in the error of Store.LegalHold when no request was sent: the legal hold
// is what it was.
var ErrNotSent = errors.New("recordings: no request was sent")

// ErrSentOnce is in the error of Store.LegalHold when one request was sent and its answer
// proves that it changed nothing: the legal hold is what it was. After any other error,
// ErrNotSent apart, the legal hold can have changed.
var ErrSentOnce = errors.New("recordings: one request was sent and changed nothing")

// Object is one stored object of a recording. Version "" means the storage
// keeps no versions (file system, unversioned bucket, records made before versions).
type Object struct {
	Key     string
	Version string
}

// Recording is a finished recording with its stored objects. EndedAt is the later of
// the end of its session and its finish: a gateway without a link sends the rest after the
// server ended the session. LockHook.Held is also asked for a recording that is not
// finished: its EndedAt is far in the future.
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
	// LegalHoldDenied means that the storage refuses to say whether an object has
	// a legal hold (s3:GetObjectLegalHold is missing). Only Store.LockConfig asks
	// that; false also means that the storage did not answer the question.
	LegalHoldDenied bool
}

// LockHook is implemented by modules that lock or hold recordings.
type LockHook interface {
	// OnFinish locks the objects of a finished recording and returns the time
	// they are kept until; zero means no rule matched.
	OnFinish(ctx context.Context, r Recording) (retainUntil time.Time, err error)
	// Held reports whether the recording must be kept; an error keeps it.
	Held(ctx context.Context, r Recording) (bool, error)
	// HoldWindows returns the held time ranges of all organizations.
	// It must return when ctx ends: the deletion of an organization asks it inside a transaction.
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
	// LegalHold turns the legal hold of the object version on or off. S3 has one
	// for a version and does not say who set it: turn off only what you set.
	LegalHold(ctx context.Context, o Object, on bool) error
	// LegalHoldOf reports whether the object version has a legal hold, whoever set
	// it. An error is no answer, never a no.
	LegalHoldOf(ctx context.Context, o Object) (on bool, err error)
	// Find returns the finished recordings of the organization that match f.
	Find(ctx context.Context, orgID uuid.UUID, f Filter) ([]Recording, error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
