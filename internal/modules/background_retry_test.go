package modules

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// started reports whether module bg's background work is on.
func (e *bgEnv) started() bool {
	b := &e.host.mods[0].bg
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}

// A start whose QueueResume fails (the database refuses to resume ee_bg)
// leaves the module stopped; Retry, as after a reload without a license
// change, starts it without running the license hooks again, and leaves a
// running module alone.
func TestRetryStartsFailedModule(t *testing.T) {
	e := startBG(t, unlicense)
	before := producers()
	e.set(granted)
	e.host.Apply(t.Context())
	require.True(t, e.started(), "positive control: the first start")
	e.set(unlicense)
	e.host.Apply(t.Context()) // pauses ee_bg
	owner := dbtest.OwnerPool(t, e.pool)
	_, err := owner.Exec(t.Context(), `CREATE FUNCTION refuse_resume() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'resume refused'; END $$;
		CREATE TRIGGER refuse_resume BEFORE UPDATE ON river_queue FOR EACH ROW
		WHEN (OLD.paused_at IS NOT NULL AND NEW.paused_at IS NULL) EXECUTE FUNCTION refuse_resume()`)
	require.NoError(t, err)

	id := e.insert(t)
	e.set(granted)
	e.host.Apply(t.Context())
	require.False(t, e.started(), "the start failed")
	assert.Equal(t, int32(2), e.p.hooks.Load(), "Apply ran the license hook")
	assert.Eventually(t, func() bool { return producers() == before }, 5*time.Second, 50*time.Millisecond, "no ee_bg producer left")
	assert.False(t, e.p.leading.Load(), "no leader")
	assert.Equal(t, "available", e.jobState(t, id))

	_, err = owner.Exec(t.Context(), `DROP TRIGGER refuse_resume ON river_queue`)
	require.NoError(t, err)
	e.host.Retry(t.Context())
	require.True(t, e.started())
	e.running(t, id)
	assert.Equal(t, int32(2), e.p.hooks.Load(), "Retry runs no license hook")

	leads := e.p.leads.Load()
	e.host.Retry(t.Context())
	assert.True(t, e.started())
	assert.Equal(t, leads, e.p.leads.Load(), "the running leader is not restarted")
	assert.Equal(t, 1, leaderLocks(t, e.pool))
	assert.Equal(t, int32(2), e.p.hooks.Load())
}
