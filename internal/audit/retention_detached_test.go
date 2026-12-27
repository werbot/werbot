package audit_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk/recordings"
)

// detachments leave query_event_203504 as a process does that ended in its detach.
var detachments = map[string]func(t *testing.T, e retEnv){
	"detached": func(t *testing.T, e retEnv) {
		_, err := e.owner.Exec(t.Context(), "ALTER TABLE query_event DETACH PARTITION query_event_203504 CONCURRENTLY", pgx.QueryExecModeSimpleProtocol)
		require.NoError(t, err)
	},
	"pending": func(t *testing.T, e retEnv) {
		conn, err := e.owner.Acquire(t.Context())
		require.NoError(t, err)
		defer conn.Release()
		reader := e.hold(t, "SELECT 1 FROM query_event LIMIT 1")
		_, err = conn.Exec(t.Context(), "SET lock_timeout = '300ms'")
		require.NoError(t, err)
		_, err = conn.Exec(t.Context(), "ALTER TABLE query_event DETACH PARTITION query_event_203504 CONCURRENTLY", pgx.QueryExecModeSimpleProtocol)
		require.Error(t, err)
		_, err = conn.Exec(t.Context(), "RESET lock_timeout")
		require.NoError(t, err)
		require.NoError(t, reader.Rollback(t.Context()))
	},
}

// TestRetentionFindsDetached: a run that finds a month which an ended process has
// detached, or was detaching, asks the holds as for any other: held, it is a partition
// again; free, it goes; and when the holds cannot be read it is left as it is.
func TestRetentionFindsDetached(t *testing.T) {
	for name, detached := range detachments {
		t.Run(name, func(t *testing.T) {
			e, a, b := newLateEnv(t)
			for _, org := range []uuid.UUID{a, b} {
				lateKinds["query"](t, e, org, in2035(3, 9), in2035(4, 2))
			}
			holds := e.holdTable(t, nil, nil)
			e.exec(t, setHold, a, in2035(3, 1), in2035(3, 10))
			detached(t, e)
			require.False(t, e.attached(t, "query_event_203504"))

			readable := holds.Windows
			holds.Windows = func(context.Context) ([]recordings.Window, error) { return nil, errors.New("db down") }
			require.ErrorContains(t, e.runIn2035(t.Context(), holds, metrics.NewRegistry()), "db down")
			assert.True(t, e.exists(t, "query_event_203504"))

			holds.Windows = readable
			require.NoError(t, e.runIn2035(t.Context(), holds, metrics.NewRegistry()))
			assert.True(t, e.attached(t, "query_event_203504"))
			assert.Equal(t, 1, e.late(t, a))
			assert.Equal(t, 1, e.late(t, b))

			detached(t, e)
			e.exec(t, "UPDATE ee_legal_hold SET released_at = now()")
			require.NoError(t, e.runIn2035(t.Context(), holds, metrics.NewRegistry()))
			assert.False(t, e.exists(t, "query_event_203504"))
		})
	}
}

// TestRetentionAttachesNotDue: a month that an ended process has detached, or was
// detaching, becomes a partition again when it is not due any more, and does not keep the
// others from their turn.
func TestRetentionAttachesNotDue(t *testing.T) {
	for name, retention := range map[string]time.Duration{"keeps for ever": 0, "keeps longer": 45 * 24 * time.Hour} {
		for how, detached := range detachments {
			t.Run(name+", "+how, func(t *testing.T) {
				e, a, _ := newLateEnv(t)
				e.queryAt(t, a, "query", in2035(4, 2))
				detached(t, e)
				require.NoError(t, audit.NewRetention(e.pool, retention, nil, metrics.NewRegistry(), discard).Run(t.Context(), in2035(5, 20)))
				assert.True(t, e.attached(t, "query_event_203504"))
				assert.Equal(t, 1, e.late(t, a))
				assert.Equal(t, retention == 0, e.exists(t, "query_event_203503"))
			})
		}
	}
}

// TestRetentionGoesOnAfterFailure: a month that cannot become a partition again, here
// for a column that it lacks, fails the run, and the months after it still have their turn.
func TestRetentionGoesOnAfterFailure(t *testing.T) {
	e, a, _ := newLateEnv(t)
	e.queryAt(t, a, "query", in2035(3, 9))
	_, err := e.owner.Exec(t.Context(), "ALTER TABLE audit_event DETACH PARTITION audit_event_203504 CONCURRENTLY", pgx.QueryExecModeSimpleProtocol)
	require.NoError(t, err)
	_, err = e.owner.Exec(t.Context(), "ALTER TABLE audit_event_203504 DROP COLUMN data")
	require.NoError(t, err)
	err = audit.NewRetention(e.pool, 45*24*time.Hour, nil, metrics.NewRegistry(), discard).Run(t.Context(), in2035(5, 20))
	require.ErrorContains(t, err, "audit_event_203504")
	assert.True(t, e.exists(t, "audit_event_203504"))
	assert.False(t, e.exists(t, "query_event_203503"))
}
