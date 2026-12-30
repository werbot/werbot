package oauth_test

import (
	"context"
	"testing"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// TestClientMetadataGC: rows that expired over a day ago go.
func TestClientMetadataGC(t *testing.T) {
	app, _ := dbtest.New(t)
	pool := dbtest.SystemPool(t, app)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `INSERT INTO oauth_client_metadata (client_id, document, expires_at, error) VALUES
		('https://old.example/c', NULL, now() - interval '25 hours', 'status 404'),
		('https://recent.example/c', '{}', now() - interval '23 hours', NULL),
		('https://live.example/c', '{}', now() + interval '1 hour', NULL)`)
	require.NoError(t, err)
	n, err := oauth.GCClientMetadata(ctx, app)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	var left []string
	rows, err := pool.Query(ctx, "SELECT client_id FROM oauth_client_metadata ORDER BY client_id")
	require.NoError(t, err)
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		left = append(left, id)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"https://live.example/c", "https://recent.example/c"}, left)

	assert.Equal(t, "oauth_client_metadata.gc", oauth.ClientMetadataGCArgs{}.Kind())
	assert.Equal(t, jobs.QueueMaintenance, oauth.ClientMetadataGCArgs{}.InsertOpts().Queue)
	assert.Len(t, oauth.RegisterJobs(river.NewWorkers(), app), 1)
}
