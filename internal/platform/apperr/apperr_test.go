package apperr_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

func TestToConnect(t *testing.T) {
	assert.NoError(t, apperr.ToConnect(nil))
	for err, code := range map[error]connect.Code{
		apperr.ErrNotFound:           connect.CodeNotFound,
		apperr.ErrAlreadyExists:      connect.CodeAlreadyExists,
		apperr.ErrInvalidArgument:    connect.CodeInvalidArgument,
		apperr.ErrPermissionDenied:   connect.CodePermissionDenied,
		apperr.ErrUnauthenticated:    connect.CodeUnauthenticated,
		apperr.ErrFailedPrecondition: connect.CodeFailedPrecondition,
		apperr.ErrUnavailable:        connect.CodeUnavailable,
	} {
		assert.Equal(t, code, connect.CodeOf(apperr.ToConnect(fmt.Errorf("x: %w", err))), err.Error())
	}

	existing := connect.NewError(connect.CodeAborted, errors.New("a"))
	assert.Same(t, existing, apperr.ToConnect(existing))

	cause := errors.New("pq: password=secret")
	var ce *connect.Error
	require.ErrorAs(t, apperr.ToConnect(cause), &ce)
	assert.Equal(t, connect.CodeInternal, ce.Code())
	assert.Equal(t, "internal error", ce.Message())
	assert.ErrorIs(t, ce, cause)

	dl := fmt.Errorf("failed to connect to `user=postgres`: %w", context.DeadlineExceeded)
	require.ErrorAs(t, apperr.ToConnect(dl), &ce)
	assert.Equal(t, connect.CodeUnavailable, ce.Code())
	assert.Equal(t, "unavailable", ce.Message())
	assert.ErrorIs(t, ce, context.DeadlineExceeded)

	cn := fmt.Errorf("query: %w", context.Canceled)
	require.ErrorAs(t, apperr.ToConnect(cn), &ce)
	assert.Equal(t, connect.CodeCanceled, ce.Code())
	assert.Equal(t, "canceled", ce.Message())
	assert.ErrorIs(t, ce, context.Canceled)
}

// TestToConnectResourceExhausted: a rate limit refusal is ResourceExhausted
// with the sentinel's text.
func TestToConnectResourceExhausted(t *testing.T) {
	var ce *connect.Error
	require.ErrorAs(t, apperr.ToConnect(apperr.ErrResourceExhausted), &ce)
	assert.Equal(t, connect.CodeResourceExhausted, ce.Code())
	assert.Equal(t, "too many requests", ce.Message())
}

type stateError string

func (e stateError) Error() string    { return "ERROR: secret detail (SQLSTATE " + string(e) + ")" }
func (e stateError) SQLState() string { return string(e) }

// TestBusy: only a wait that the database gave up is busy, and the text tells nothing of
// the statement; ToConnect keeps it internal.
func TestBusy(t *testing.T) {
	assert.NoError(t, apperr.Busy(nil))
	for err, code := range map[error]connect.Code{
		stateError("57014"): connect.CodeUnavailable, stateError("55P03"): connect.CodeUnavailable,
		stateError("40P01"): connect.CodeInternal, apperr.ErrNotFound: connect.CodeNotFound,
	} {
		assert.Equal(t, code, connect.CodeOf(apperr.Busy(fmt.Errorf("x: %w", err))), err.Error())
	}
	err := apperr.Busy(stateError("57014"))
	assert.Equal(t, "unavailable: busy, try again later", err.Error())
	assert.ErrorIs(t, err, stateError("57014"))
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(apperr.ToConnect(stateError("57014"))))
}
