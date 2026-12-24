package app

import (
	"log/slog"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/tenancy"
)

// TestPurgeJobRegistered: the server works orglife.purge, runs it every hour
// without an organization, and works the job that it queues for one.
func TestPurgeJobRegistered(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	kinds := registeredKinds(t, s.d.workers)
	assert.Contains(t, kinds, "orglife.purge")
	assert.Contains(t, kinds, "orglife.purge_own")
	assert.True(t, tenancy.SystemJobs[orglife.PurgeArgs{}.Kind()])
	assert.False(t, tenancy.SystemJobs[orglife.PurgeOwnArgs{}.Kind()])
	assert.Len(t, tenancy.SystemJobs, 25)

	var ids []string
	for _, p := range s.d.periodic {
		opts := reflect.ValueOf(p).Elem().FieldByName("opts") // River has no API that names them
		require.Equal(t, reflect.Pointer, opts.Kind(), "river.PeriodicJob no longer keeps opts: update this test")
		ids = append(ids, opts.Elem().FieldByName("ID").String())
	}
	assert.Contains(t, ids, "orglife.purge")
}
