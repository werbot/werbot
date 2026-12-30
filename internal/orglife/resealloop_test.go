package orglife

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestResealPace: soon while something is left, then hourly, and daily after a
// day without anything; whatever appears starts it again.
func TestResealPace(t *testing.T) {
	t.Parallel()
	var p pace
	var got []time.Duration
	for range 8 {
		got = append(got, p.next(false))
	}
	m := time.Minute
	assert.Equal(t, []time.Duration{m, 2 * m, 4 * m, 8 * m, 16 * m, 32 * m, 60 * m, 60 * m}, got)
	for range 24 {
		assert.Equal(t, time.Hour, p.next(true))
	}
	assert.Equal(t, 24*time.Hour, p.next(true))
	assert.Equal(t, 24*time.Hour, p.next(true))
	assert.Equal(t, m, p.next(false))
	assert.Equal(t, time.Hour, p.next(true))
}

// TestResealReport: a look is logged when its result changes, and once a day
// while something is left.
func TestResealReport(t *testing.T) {
	t.Parallel()
	var r report
	now, broken := time.Now(), errors.New("x")
	for i, c := range []struct {
		left  int
		err   error
		after time.Duration
		want  bool
	}{
		{0, nil, 0, true}, {0, nil, 48 * time.Hour, false}, {3, nil, 0, true}, {3, nil, time.Hour, false}, {2, nil, time.Hour, true},
		{2, nil, 24 * time.Hour, true}, {2, broken, 0, true}, {2, errors.New("x"), time.Hour, false}, {2, broken, 24 * time.Hour, true}, {0, nil, 0, true},
	} {
		now = now.Add(c.after)
		assert.Equal(t, c.want, r.changed(c.left, c.err, now), "look %d", i)
	}
}

// lines passes on each line that is logged.
type lines chan string

func (l lines) Write(p []byte) (int, error) { l <- string(p); return len(p), nil }

// TestKeepResealed: the loop looks at once, says what it finds and ends with
// its context.
func TestKeepResealed(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	k := r.keys(t, r.box)
	c := r.client(t, k, slog.New(slog.DiscardHandler))
	run := func() (line string) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done, log := make(chan struct{}), make(lines)
		go func() {
			defer close(done)
			KeepResealed(ctx, r.pool, c, r.box.KeyID(), slog.New(slog.NewTextHandler(log, nil)))
		}()
		limit := time.After(10 * time.Second)
		select {
		case line = <-log:
		case <-limit:
			t.Fatal("nothing was logged")
		}
		cancel()
		select {
		case <-done:
		case <-limit:
			t.Fatal("the loop did not end")
		}
		return line
	}
	line := run()
	assert.Len(t, r.queued(t), 2)
	assert.Contains(t, line, "moving stored secrets to the keys of their organizations")
	assert.Contains(t, line, "organizations=2")
	for _, tn := range []uuid.UUID{r.a.ID, r.b.ID} {
		_, err := Reseal(t.Context(), r.pool, k, tn)
		require.NoError(t, err)
	}
	assert.Contains(t, run(), "stored secrets of all organizations are sealed with their own keys")
	assert.Equal(t, r.box.KeyID(), r.resealedKeyID(t))
}

// TestKeepResealedFirstLookFails: the jobs that wait for another try run at
// the first look that goes through, not only when the very first one does.
// Later looks leave them waiting.
func TestKeepResealedFirstLookFails(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	c := r.client(t, r.keys(t, r.box), slog.New(slog.DiscardHandler))
	both := func(state string) []string {
		return []string{r.a.ID.String() + " " + state, r.b.ID.String() + " " + state}
	}
	wait := func() {
		t.Helper()
		r.exec(t, "UPDATE river_job SET state = 'scheduled', scheduled_at = now() + interval '1 day' WHERE kind = 'orglife.reseal'")
		require.ElementsMatch(t, both("scheduled"), r.queued(t))
	}
	_, err := EnqueueReseal(t.Context(), r.pool, c, r.box.KeyID(), false)
	require.NoError(t, err)
	wait()

	log := &bytes.Buffer{}
	l := looker{pool: r.pool, client: c, keyID: r.box.KeyID(), logger: slog.New(slog.NewTextHandler(log, nil)), now: true}
	owner := dbtest.OwnerPool(t, r.pool)
	_, err = owner.Exec(t.Context(), "ALTER TABLE installation RENAME resealed_key_id TO away")
	require.NoError(t, err)
	assert.False(t, l.look(t.Context()))
	assert.Contains(t, log.String(), "cannot tell which stored secrets still have the installation key")
	assert.ElementsMatch(t, both("scheduled"), r.queued(t), "rolled back")
	_, err = owner.Exec(t.Context(), "ALTER TABLE installation RENAME away TO resealed_key_id")
	require.NoError(t, err)

	assert.False(t, l.look(t.Context()))
	assert.ElementsMatch(t, both("available"), r.queued(t))
	wait()
	assert.False(t, l.look(t.Context()))
	assert.ElementsMatch(t, both("scheduled"), r.queued(t), "the running server lets them wait")
}
