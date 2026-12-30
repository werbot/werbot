package notify

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// hangingMailer sends until the server stops, and then fails with err.
type hangingMailer struct {
	started chan struct{}
	err     error
}

func (m hangingMailer) Send(ctx context.Context, _, _, _ string) error {
	close(m.started)
	<-ctx.Done()
	return m.err
}

// TestStopInLastAttempt: River decides what becomes of an email that is being sent for
// the last time when the server stops. It hands the job to another server after the
// cancellation only; after any other error the email is given up, and Failed hears of it.
func TestStopInLastAttempt(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		state   string
		attempt int
		told    bool
	}{
		"cancelled": {context.Canceled, "available", 4, false},
		"no answer": {errors.New("dial failed: read tcp: i/o timeout"), "discarded", 5, true},
	} {
		t.Run(name, func(t *testing.T) {
			pool, _ := dbtest.New(t)
			sys, box, ref := dbtest.SystemPool(t, pool), newBox(t, 1), uuid.New()
			mailer := hangingMailer{make(chan struct{}), tc.err}
			var told []uuid.UUID
			w := NewWorker(mailer, box)
			w.Failed = func(ctx context.Context, ref uuid.UUID) error {
				told = append(told, ref)
				return ctx.Err()
			}
			workers := river.NewWorkers()
			river.AddWorker(workers, w)
			client, err := jobs.NewClient(pool, workers, nil, slog.New(slog.DiscardHandler))
			require.NoError(t, err)
			require.NoError(t, dbx.System(t.Context(), pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
				return NewQueue(client, box).EnqueueRefTx(t.Context(), tx, "ann@x.example.test", "password_reset", ref,
					map[string]string{"url": "https://w.example.test/x", "name": "Ann"})
			}))
			_, err = sys.Exec(t.Context(), "UPDATE river_job SET attempt = 4, max_attempts = 5")
			require.NoError(t, err)
			require.NoError(t, client.Start(t.Context()))
			select {
			case <-mailer.started:
			case <-time.After(20 * time.Second):
				t.Error("the email is not sent")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			require.NoError(t, client.StopAndCancel(ctx))

			var state string
			var attempt int
			require.NoError(t, sys.QueryRow(ctx, "SELECT state, attempt FROM river_job WHERE kind = 'send_email'").Scan(&state, &attempt))
			assert.Equal(t, tc.state, state)
			assert.Equal(t, tc.attempt, attempt)
			if tc.told {
				assert.Equal(t, []uuid.UUID{ref}, told)
			} else {
				assert.Empty(t, told)
			}
		})
	}
}
