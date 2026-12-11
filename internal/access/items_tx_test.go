package access_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// sqlLog records the SQL each connection of a pool sends.
type sqlLog struct {
	mu  sync.Mutex
	sql []string
}

func (l *sqlLog) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sql = append(l.sql, d.SQL)
	return ctx
}

func (*sqlLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestItemsReadOnlyTx: Items reads every source in one read-only
// repeatable-read transaction, so a campaign snapshot is consistent.
func TestItemsReadOnlyTx(t *testing.T) {
	_, url := dbtest.New(t)
	cfg, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	log := &sqlLog{}
	cfg.ConnConfig.Tracer = log
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	_, err = access.New(pool, nil, nil, access.Config{}).Items(t.Context(), uuid.New(), sdk.AccessScope{})
	require.NoError(t, err)
	log.mu.Lock()
	defer log.mu.Unlock()
	require.Len(t, log.sql, 7, "begin, five reads, commit")
	assert.Contains(t, strings.ToLower(log.sql[0]), "begin isolation level repeatable read read only")
	assert.Equal(t, "commit", strings.ToLower(log.sql[6]))
}
