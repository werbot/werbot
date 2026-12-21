package usage

import (
	"log/slog"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/tenancy"
)

// TestPrune: in every organization the row on the cutoff day stays and the
// one of the day before goes.
func TestPrune(t *testing.T) {
	e := newEnv(t)
	cutoff := noon.AddDate(0, 0, -400)
	var want []row
	for _, tn := range []struct{ org, subject [16]byte }{{e.a.ID, e.a.Owner}, {e.b.ID, e.b.Owner}} {
		e.add(t, tn.org, cutoff.AddDate(0, 0, -1), KindHuman, tn.subject)
		e.add(t, tn.org, cutoff, KindHuman, tn.subject)
		e.add(t, tn.org, noon, KindHuman, tn.subject)
		want = append(want, row{tn.org, "2026-02-07", KindHuman, tn.subject}, row{tn.org, "2027-03-14", KindHuman, tn.subject})
	}
	require.Len(t, e.rows(t), 6)
	require.NoError(t, prune(t.Context(), e.pool, noon))
	assert.ElementsMatch(t, want, e.rows(t))
}

func TestRegisterJobs(t *testing.T) {
	e := newEnv(t)
	assert.Equal(t, "usage.prune", PruneArgs{}.Kind())
	assert.Equal(t, jobs.QueueMaintenance, PruneArgs{}.InsertOpts().Queue)
	assert.Equal(t, noon.Add(24*time.Hour), pruneSchedule.Next(noon))
	assert.True(t, tenancy.SystemJobs["usage.prune"], "the job runs without an organization")

	workers := river.NewWorkers()
	c, err := jobs.NewClient(e.pool, workers, RegisterJobs(workers, e.pool), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	assert.True(t, c.PeriodicJobs().RemoveByID("usage.prune"))
}
