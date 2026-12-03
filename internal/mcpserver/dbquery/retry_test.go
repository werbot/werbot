package dbquery

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pending is a try that always answers pending_approval and counts its runs.
func pending(tries *int) func(context.Context) (Result, error) {
	return func(context.Context) (Result, error) {
		*tries++
		return Result{Status: StatusPending, ApprovalID: "a1"}, nil
	}
}

// A query that stays pending runs every approvalPoll for pendingAfter, then
// answers its last pending_approval.
func TestPollApprovalTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tries, start := 0, time.Now()
		res, err := pollApproval(t.Context(), pending(&tries))
		require.NoError(t, err)
		assert.Equal(t, Result{Status: StatusPending, ApprovalID: "a1"}, res)
		assert.Equal(t, 11, tries, "at 0s, 5s, … 50s")
		assert.Equal(t, pendingAfter, time.Since(start))
	})
}

// An error or a result other than pending_approval ends the poll at once.
func TestPollApprovalStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom, tries := errors.New("boom"), 0
		_, err := pollApproval(t.Context(), func(context.Context) (Result, error) {
			tries++
			return Result{Status: StatusPending}, boom
		})
		require.ErrorIs(t, err, boom)
		assert.Equal(t, 1, tries)

		start := time.Now()
		res, err := pollApproval(t.Context(), func(context.Context) (Result, error) {
			return Result{Status: StatusDenied, Message: "werbot: query denied: x"}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, StatusDenied, res.Status)
		assert.Zero(t, time.Since(start))
	})
}

// A call that ends while it waits answers the last pending_approval.
func TestPollApprovalContextDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
		defer cancel()
		tries := 0
		res, err := pollApproval(ctx, pending(&tries))
		require.NoError(t, err)
		assert.Equal(t, StatusPending, res.Status)
		assert.Equal(t, "a1", res.ApprovalID)
		assert.Equal(t, 2, tries, "at 0s and 5s; the call ended at 7s")
	})
}
