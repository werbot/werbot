package orglife

import (
	"bytes"
	"errors"
	"testing"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestResealKeyInAnotherDatabase: the connections of the keys reach another
// database than the values, as they may for a while after a failover. Whether
// the database of the values has no key of the organization or another one,
// nothing in it changes, the organization is reported and tried again a day
// later.
func TestResealKeyInAnotherDatabase(t *testing.T) {
	t.Parallel()
	for name, hasKey := range map[string]bool{"no key": false, "another key": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			if hasKey {
				_, _, err := r.keys(t, r.box).Seal(t.Context(), r.a.ID, nil)
				require.NoError(t, err)
			}
			elsewhere, _ := dbtest.New(t)
			_, err := dbtest.SystemPool(t, elsewhere).Exec(t.Context(), "INSERT INTO organization (id, name) VALUES ($1, 'a')", r.a.ID)
			require.NoError(t, err)
			k, err := orgkey.New(t.Context(), elsewhere, r.box)
			require.NoError(t, err)
			t.Cleanup(k.Close)
			before := r.dump(t, r.a.ID)

			res, err := Reseal(t.Context(), r.pool, k, r.a.ID)
			require.ErrorIs(t, err, errDiffer)
			assert.Zero(t, res)
			log := &bytes.Buffer{}
			require.ErrorIs(t, r.work(t, k, r.a.ID, 1, log), errDiffer, "tried again soon")
			snooze, ok := errors.AsType[*river.JobSnoozeError](r.work(t, k, r.a.ID, resealTries, log))
			require.True(t, ok)
			assert.Equal(t, resealAgain, snooze.Duration)
			assert.Contains(t, log.String(), "secrets of an organization cannot be moved to its key")
			assert.Contains(t, log.String(), r.a.ID.String())
			assert.Equal(t, before, r.dump(t, r.a.ID))

			_, err = Reseal(t.Context(), r.pool, r.keys(t, r.box), r.a.ID)
			require.NoError(t, err, "control: with the keys of the same database")
			r.requireMoved(t, r.keys(t, r.box), r.a)
		})
	}
}
