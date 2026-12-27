package dbx_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

func TestLost(t *testing.T) {
	_, unconnected := pgconn.Connect(t.Context(), "postgres://x@127.0.0.1:1/x?sslmode=disable")
	require.Error(t, unconnected)
	pool, _ := dbtest.New(t)
	cfg := pool.Config().ConnConfig
	cfg.Database = "nowhere"
	_, refused := pgx.ConnectConfig(t.Context(), cfg)
	require.ErrorContains(t, refused, "SQLSTATE 3D000")
	for want, errs := range map[bool][]error{
		true: {unconnected, io.EOF, io.ErrUnexpectedEOF, net.ErrClosed, &net.OpError{Err: errors.New("reset")}, pgconn.ErrConnClosed,
			context.DeadlineExceeded, &pgconn.PgError{Code: "57P01"}, &pgconn.PgError{Code: "57P03"}, &pgconn.PgError{Code: "53300"},
			&pgconn.PgError{Code: "25006"}, &pgconn.PgError{Code: "08006"}, refused},
		false: {nil, pgx.ErrNoRows, context.Canceled, errors.New("other"), &pgconn.PgError{Code: "42P01"}, &pgconn.PgError{Code: "57014"}},
	} {
		for _, err := range errs {
			assert.Equal(t, want, dbx.Lost(err), "%v", err)
			if err != nil {
				assert.Equal(t, want, dbx.Lost(fmt.Errorf("wrapped: %w", err)), "%v", err)
			}
		}
	}
}

// TestRepeatable: Again goes on after a lost database only with Repeatable, and the next try
// sees what a COMMIT without an answer has left.
func TestRepeatable(t *testing.T) {
	pool, _ := dbtest.New(t)
	own, o := dbtest.WithOutage(t, pool)
	begin := func(ctx context.Context, fn func(pgx.Tx) error) error {
		return dbx.System(ctx, own, dbx.ReasonRate, fn)
	}
	busy := errors.New("busy")
	for name, c := range map[string]struct {
		lose   func(sql string, stay bool)
		stay   bool
		counts []int // that the tries read
		err    error
	}{
		"statement": {o.Lose, false, []int{0, 1}, nil},
		"commit":    {o.LoseCommit, false, []int{1, 2}, nil},
		"for good":  {o.LoseCommit, true, []int{1}, busy},
	} {
		t.Run(name, func(t *testing.T) {
			defer o.Back()
			try := func(begin func(context.Context, func(pgx.Tx) error) error) (counts []int, err error) {
				c.lose("lost_test", c.stay)
				err = dbx.Again(t.Context(), busy, begin, func(ctx context.Context, tx pgx.Tx) error {
					var n int
					err := tx.QueryRow(ctx, `/* lost_test */ INSERT INTO rate_limit AS r (key, window_start, count) VALUES ($1, 'epoch', 1)
						ON CONFLICT (key, window_start) DO UPDATE SET count = r.count + 1 RETURNING count`, name).Scan(&n)
					counts = append(counts, n)
					return err
				})
				return counts, err
			}
			counts, err := try(dbx.Repeatable(begin))
			require.ErrorIs(t, err, c.err)
			assert.Equal(t, c.counts, counts)
			o.Back()
			_, err = try(begin)
			assert.True(t, dbx.Lost(err), "%v", err)
			o.Back()
		})
	}
}
