package credential

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// TestKeyFailure: a wrong or missing key or a wrong value is a refusal, a
// database that did not answer is unavailable. The client does not see the
// cause; the log has it with the organization, except for a caller that left.
func TestKeyFailure(t *testing.T) {
	const wrong, later = "the secret cannot be decrypted", "the encryption key of the organization cannot be read now, try again"
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	for name, c := range map[string]struct {
		cause error
		code  connect.Code
		text  string
	}{
		"no key":       {orgkey.ErrNoKey, connect.CodeFailedPrecondition, wrong},
		"unknown key":  {secretbox.ErrUnknownKey, connect.CodeFailedPrecondition, wrong},
		"wrong value":  {errors.New("cipher: message authentication failed"), connect.CodeFailedPrecondition, wrong},
		"statement":    {&pgconn.PgError{Code: "57014"}, connect.CodeUnavailable, later},
		"wait ran out": {context.DeadlineExceeded, connect.CodeUnavailable, later},
		"caller left":  {context.Canceled, connect.CodeCanceled, "canceled"},
	} {
		var logs bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		org, cause := uuid.New(), fmt.Errorf("orgkey: read: %w", c.cause)
		got := keyFailure(t.Context(), org, wrong, cause)
		require.ErrorIs(t, got, c.cause, name)
		require.NotErrorIs(t, got, apperr.ErrNotFound, name)
		var ce *connect.Error
		require.ErrorAs(t, apperr.ToConnect(got), &ce)
		assert.Equal(t, c.code, ce.Code(), name)
		assert.Equal(t, c.text, ce.Message(), name)
		if c.code == connect.CodeCanceled {
			assert.Empty(t, logs.String(), name)
			continue
		}
		assert.Contains(t, logs.String(), org.String(), name)
		assert.Contains(t, logs.String(), c.cause.Error(), name)
	}
}
