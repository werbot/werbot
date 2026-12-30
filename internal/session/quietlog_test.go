package session

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// logLines captures the default log and returns its lines since the last call.
func logLines(t *testing.T) func() []string {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []string {
		defer logs.Reset()
		return strings.Split(strings.TrimSpace(logs.String()), "\n")
	}
}

// TestQuietLog: a failure that repeats is one line a minute for each organization and
// message, and the next line says how many were left out. Another organization and
// another failure have lines of their own.
func TestQuietLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines := logLines(t)
		var q quietLog
		a, b := uuid.New(), uuid.New()
		fail := func(org uuid.UUID, msg string) {
			q.log(t.Context(), slog.LevelError, org, msg, "err", errors.New("down"))
		}
		for range 100 {
			fail(a, "bucket failed")
			time.Sleep(500 * time.Millisecond)
		}
		got := lines()
		require.Len(t, got, 1)
		assert.Contains(t, got[0], "level=ERROR msg=\"bucket failed\" org_id="+a.String()+" err=down")
		assert.NotContains(t, got[0], "suppressed")

		fail(b, "bucket failed")
		fail(a, "key failed")
		got = lines()
		require.Len(t, got, 2)
		assert.Contains(t, got[0], b.String())
		assert.Contains(t, got[1], "key failed")

		time.Sleep(10 * time.Second)
		fail(a, "bucket failed")
		got = lines()
		require.Len(t, got, 1)
		assert.Contains(t, got[0], "suppressed=99")
		time.Sleep(time.Minute)
		fail(a, "bucket failed")
		assert.NotContains(t, lines()[0], "suppressed", "the count starts again")
	})
}

// TestQuietLogFull: the memory for it has an end. With no room left a line is written
// each time, and what is older than a minute makes room.
func TestQuietLogFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines := logLines(t)
		var q quietLog
		for range quietKeys {
			q.log(t.Context(), slog.LevelWarn, uuid.New(), "failed")
		}
		require.Len(t, lines(), quietKeys)
		late := uuid.New()
		q.log(t.Context(), slog.LevelWarn, late, "failed")
		q.log(t.Context(), slog.LevelWarn, late, "failed")
		assert.Len(t, lines(), 2)
		assert.Len(t, q.last, quietKeys)

		time.Sleep(time.Minute)
		q.log(t.Context(), slog.LevelWarn, late, "failed")
		q.log(t.Context(), slog.LevelWarn, late, "failed")
		assert.Len(t, lines(), 1)
		assert.Len(t, q.last, 1)
	})
}

// TestWaitingBucketLogsOnce: a recording that waits for its own bucket is tried again and
// again, and so is its lock; the log gets one line of each failure. The storage of the
// installation is not theirs to be quiet about: its failures are logged elsewhere.
func TestWaitingBucketLogsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lines := logLines(t)
		a, b := uuid.New(), uuid.New()
		for i := range 20 {
			err := fmt.Errorf("put: code %d", i)
			for _, org := range []uuid.UUID{a, b} {
				require.Error(t, writing.requestFailure(t.Context(), org, "org:1", err))
				require.Error(t, writing.storesFailure(t.Context(), org, err))
				require.Error(t, reading.keyFailure(t.Context(), org, err))
			}
		}
		got := lines()
		assert.Len(t, got, 6, "three failures of two organizations")
		for _, line := range got {
			assert.Contains(t, line, "level=ERROR")
			assert.Contains(t, line, "code 0")
		}
	})
}
