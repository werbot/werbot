package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// TestAnswers: what a failure of the key or of a store answers and whether the
// server logs it. The gateway shows no cause to the operator of the server, so
// the log is where a failure of one organization is found. A caller that left is
// no failure.
func TestAnswers(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	left := fmt.Errorf("read: %w", context.Canceled)
	silent := fmt.Errorf("read: %w", &pgconn.PgError{Message: "too many clients"})
	refusal := fmt.Errorf("denied: %w", apperr.ErrPermissionDenied)
	key := func(a answers, err error) error { return a.keyFailure(t.Context(), uuid.New(), err) }
	stores := func(a answers, err error) error { return a.storesFailure(t.Context(), uuid.New(), err) }
	request := func(kind string) func(answers, error) error {
		return func(a answers, err error) error { return a.requestFailure(t.Context(), uuid.New(), kind, err) }
	}
	for name, tc := range map[string]struct {
		answer         func(answers, error) error
		cause          error
		reads, writes  error
		logged, passed bool // passed: the caller reads the text of the cause
	}{
		"key lost":             {key, orgkey.ErrNoKey, apperr.ErrFailedPrecondition, apperr.ErrResourceExhausted, true, false},
		"key not given":        {key, silent, apperr.ErrUnavailable, apperr.ErrUnavailable, true, false},
		"key, caller left":     {key, left, context.Canceled, context.Canceled, false, true},
		"secret, key lost":     {stores, orgkey.ErrNoKey, apperr.ErrFailedPrecondition, apperr.ErrResourceExhausted, true, false},
		"secret, other key":    {stores, secretbox.ErrUnknownKey, apperr.ErrFailedPrecondition, apperr.ErrResourceExhausted, true, false},
		"settings not given":   {stores, silent, apperr.ErrUnavailable, apperr.ErrUnavailable, true, false},
		"settings refused":     {stores, refusal, apperr.ErrUnavailable, apperr.ErrResourceExhausted, true, false},
		"no place":             {stores, fmt.Errorf("busy: %w", apperr.ErrUnavailable), apperr.ErrUnavailable, apperr.ErrResourceExhausted, true, true},
		"stores, caller left":  {stores, left, context.Canceled, context.Canceled, false, true},
		"own bucket":           {request("org:1"), refusal, apperr.ErrUnavailable, apperr.ErrResourceExhausted, true, true},
		"own, caller left":     {request("org:1"), left, apperr.ErrUnavailable, apperr.ErrUnavailable, false, true},
		"installation storage": {request("s3"), refusal, apperr.ErrUnavailable, apperr.ErrUnavailable, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			for _, do := range []struct {
				a    answers
				want error
			}{{reading, tc.reads}, {writing, tc.writes}} {
				want := do.want
				logs.Reset()
				err := tc.answer(do.a, tc.cause)
				require.ErrorIs(t, err, want)
				for _, other := range []error{apperr.ErrPermissionDenied, apperr.ErrFailedPrecondition, apperr.ErrUnavailable, apperr.ErrResourceExhausted} {
					assert.Equal(t, errors.Is(want, other), errors.Is(err, other), "%v", other)
				}
				assert.Equal(t, tc.logged, logs.Len() > 0)
				if tc.logged {
					assert.Contains(t, logs.String(), tc.cause.Error())
				}
				if tc.passed {
					assert.Contains(t, err.Error(), tc.cause.Error())
				} else {
					assert.NotContains(t, err.Error(), tc.cause.Error())
				}
			}
		})
	}
}
