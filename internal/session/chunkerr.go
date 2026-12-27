package session

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// answers are the codes of failures that belong to one organization: its data
// key and its own bucket. A database or a storage of the installation that does
// not answer is always apperr.ErrUnavailable.
type answers struct{ key, store error }

var (
	reading = answers{key: apperr.ErrFailedPrecondition, store: apperr.ErrUnavailable}
	// The gateway keeps what is refused with either code and tries it again. On
	// ErrUnavailable it stops for all sessions, on ErrResourceExhausted it goes on
	// with the others.
	writing = answers{key: apperr.ErrResourceExhausted, store: apperr.ErrResourceExhausted}
)

// failures has the log lines of all answers of the server: a gateway sends what waits
// again and again.
var failures quietLog

// storesFailure is the error of a caller of Stores for orgID. An
// apperr.ErrUnavailable of Stores has a text for the caller; of any other err the
// caller learns nothing, except that the data key failed.
func (a answers) storesFailure(ctx context.Context, orgID uuid.UUID, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, orgkey.ErrNoKey) || errors.Is(err, secretbox.ErrUnknownKey) {
		return a.keyFailure(ctx, orgID, err)
	}
	failures.log(ctx, slog.LevelError, orgID, "recording: no store for the organization", "err", err)
	switch {
	case errors.Is(err, apperr.ErrUnavailable):
		return &storeError{"recording store: " + err.Error(), a.store}
	case orgkey.Unavailable(err): // the database
		return &storeError{"recording store: unavailable", apperr.ErrUnavailable}
	}
	return &storeError{"recording store: unavailable", a.store}
}

// requestFailure is the error of a request to a store of kind that failed with err.
func (a answers) requestFailure(ctx context.Context, orgID uuid.UUID, kind string, err error) error {
	code := apperr.ErrUnavailable
	if strings.HasPrefix(kind, storeOrg) && !errors.Is(err, context.Canceled) {
		failures.log(ctx, slog.LevelError, orgID, "recording: the own bucket of the organization failed", "err", err)
		code = a.store
	}
	return &requestError{storeError{"recording store: unavailable: " + err.Error(), code}, err}
}

// keyFailure is the error of a data key of orgID that failed with err. A caller
// that left gets its own error, and nothing is logged.
func (a answers) keyFailure(ctx context.Context, orgID uuid.UUID, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	failures.log(ctx, slog.LevelError, orgID, "recording: the encryption key of the organization cannot be read", "err", err)
	if orgkey.Unavailable(err) {
		return &keyError{"the encryption key of the organization cannot be read now, try again", apperr.ErrUnavailable, err}
	}
	return &keyError{"the encryption key of the organization cannot be read; ask the operator", a.key, err}
}

// storeError is a store that failed. It does not wrap the cause: an apperr in
// there could make the answer a refusal, on which the gateway gives the
// recording up.
type storeError struct {
	text string
	code error
}

func (e *storeError) Error() string { return e.text }
func (e *storeError) Unwrap() error { return e.code }

// requestError is the storeError of a request.
type requestError struct {
	storeError
	cause error
}

// ErrorCode is the code of the answer, as recstore gives it, or "" without one.
func (e *requestError) ErrorCode() string {
	if answer, ok := errors.AsType[interface {
		error
		ErrorCode() string
	}](e.cause); ok {
		return answer.ErrorCode()
	}
	return ""
}

// keyError is a data key that could not be used. Its text is for the caller;
// the cause is logged and stays for errors.Is.
type keyError struct {
	text        string
	code, cause error
}

func (e *keyError) Error() string   { return e.text }
func (e *keyError) Unwrap() []error { return []error{e.code, e.cause} }
