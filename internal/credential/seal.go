package credential

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// secretError is a secret that could not be sealed or opened. Its text is for
// the client; the cause is logged and stays for errors.Is. code is never
// apperr.ErrNotFound, which the gateway paths take for "no credential"; the cause
// is it only when the organization itself is gone.
type secretError struct {
	text        string
	code, cause error
}

func (e *secretError) Error() string   { return e.text }
func (e *secretError) Unwrap() []error { return []error{e.code, e.cause} }

// keyFailure is the error of a failed seal or open of orgID, and the only place
// that decides what it means: a wrong or missing key or a wrong value is
// refused with text, a database that did not give the key is unavailable. A
// caller that left gets its own error, and nothing is logged.
func keyFailure(ctx context.Context, orgID uuid.UUID, text string, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	slog.ErrorContext(ctx, "credential: "+text, "org_id", orgID, "err", err)
	if orgkey.Unavailable(err) {
		return &secretError{"the encryption key of the organization cannot be read now, try again", apperr.ErrUnavailable, err}
	}
	return &secretError{text, apperr.ErrFailedPrecondition, err}
}

// seal encrypts plain with the key of orgID, for a row of that organization.
//
// Replace, UpdateSecretStore, createCA and Upstream.save call it inside a
// transaction. That is safe: the keys have connections of their own, and none
// of these transactions inserts the organization or holds its row FOR UPDATE,
// which is all a new key waits for (package orgkey).
func (s *Service) seal(ctx context.Context, orgID uuid.UUID, plain []byte) (ciphertext []byte, keyID string, err error) {
	ciphertext, keyID, err = s.keys.Seal(ctx, orgID, plain)
	if err != nil {
		return nil, "", keyFailure(ctx, orgID, "the secret cannot be encrypted", err)
	}
	return ciphertext, keyID, nil
}

// canSeal proves that a secret of orgID can be sealed, before something that
// works only once is spent on getting that secret. Afterwards the key is cached.
func (s *Service) canSeal(ctx context.Context, orgID uuid.UUID) error {
	_, _, err := s.seal(ctx, orgID, nil)
	return err
}

// open decrypts a value of a row of orgID, sealed with the key of the
// organization or with an installation key.
func (s *Service) open(ctx context.Context, orgID uuid.UUID, ciphertext []byte, keyID string) ([]byte, error) {
	plain, err := s.keys.Open(ctx, orgID, ciphertext, keyID)
	if err != nil {
		return nil, keyFailure(ctx, orgID, "the secret cannot be decrypted", err)
	}
	return plain, nil
}
