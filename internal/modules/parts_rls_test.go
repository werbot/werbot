package modules

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// TestBuildPartsUnderRLS: under the organization policy of resource, a part
// that reads resource without an organization filter gets the rows of the
// organization it is built for and none of another organization.
func TestBuildPartsUnderRLS(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := t.Context()
	// The policy 00761 puts on resource (idempotent).
	_, err := dbtest.OwnerPool(t, pool).Exec(ctx, "SELECT werbot_org_rls('resource')")
	require.NoError(t, err)
	a, b := dbtest.Seed(t, pool), dbtest.Seed(t, pool)
	var orgs int
	require.NoError(t, dbtest.SystemPool(t, pool).QueryRow(ctx, "SELECT count(DISTINCT org_id) FROM resource").Scan(&orgs))
	require.Equal(t, 2, orgs, "positive control: both organizations have resources")

	seen := part{name: "p", build: func(ctx context.Context, tx pgx.Tx, _, _ uuid.UUID) ([]byte, error) {
		rows, _ := tx.Query(ctx, "SELECT DISTINCT org_id::text FROM resource ORDER BY 1")
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		return []byte(strings.Join(ids, ",")), err
	}}
	h := partsHost(t, pool, grants{}, metrics.NewRegistry(), slog.New(slog.DiscardHandler), partModule("p", seen))
	for _, f := range []dbtest.Fixture{a, b} {
		parts, failed, err := h.BuildParts(ctx, f.OrgID, f.GatewayID)
		require.NoError(t, err)
		require.Empty(t, failed)
		assert.Equal(t, f.OrgID.String(), string(parts["p"]), "the organization's rows only")
	}
}
