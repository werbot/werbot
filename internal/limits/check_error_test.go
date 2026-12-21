package limits

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

var errTx = errors.New("connection lost")

// failTx fails the query named fail.
type failTx struct {
	pgx.Tx
	fail string
}

func (tx failTx) hit(sql string) bool { return strings.Contains(sql, "name: "+tx.fail+" ") }

func (tx failTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if tx.hit(sql) {
		return pgconn.CommandTag{}, errTx
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func (tx failTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if tx.hit(sql) {
		return nil, errTx
	}
	return tx.Tx.Query(ctx, sql, args...)
}

func (tx failTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if tx.hit(sql) {
		return errRow{}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

type errRow struct{}

func (errRow) Scan(...any) error { return errTx }

// TestCheckDatabaseError: when the limit cannot be read, locked or counted,
// the check fails, and not as a reached limit.
func TestCheckDatabaseError(t *testing.T) {
	e := newEnv(t)
	for _, tt := range []struct {
		limit sdk.Limit
		query string
	}{
		{sdk.LimitGatewayPools, "GetOrgLimit"},
		{sdk.LimitGatewayPools, "LockLimit"},
		{sdk.LimitGatewayPools, "CountPools"},
		{sdk.LimitActiveHumans, "CountHumans"},
		{sdk.LimitActiveAgents, "CountAgents"},
		{sdk.LimitRelayConnections, "CountRelaySessions"},
	} {
		e.limit(e.a.ID, tt.limit, 100)
		require.NoError(t, e.check(t, e.a.ID, tt.limit, uuid.Nil), tt.query)
		org := e.svc.For(t.Context(), e.a.ID)
		err := e.inOrg(t, e.a.ID, func(tx pgx.Tx) error {
			return org.Check(t.Context(), failTx{tx, tt.query}, tt.limit)
		})
		require.ErrorIs(t, err, errTx, tt.query)
		assert.NotErrorIs(t, err, sdk.ErrLimitReached, tt.query)
	}
}
