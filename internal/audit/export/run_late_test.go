package export

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

// age moves the creation time of audit event id ago into the past; the
// month partition of that time is created first (Ruling C22).
func (e *runEnv) age(t *testing.T, id uuid.UUID, ago time.Duration) time.Time {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), "SELECT werbot_month_partitions('audit_event', now() - $1::interval, now())", ago.String())
	require.NoError(t, err)
	var at time.Time
	require.NoError(t, e.pool.QueryRow(t.Context(),
		"UPDATE audit_event SET created_at = now() - $2::interval WHERE id = $1 RETURNING created_at", id, ago.String()).Scan(&at))
	return at.UTC()
}

// window is a fake kind with MaxEventAge maxAge.
func window(f *fakeSIEM, name string, maxAge time.Duration) sdk.AuditSinkKind {
	return f.kind(name, func(k *sdk.AuditSinkKind) { k.MaxEventAge = maxAge })
}

func TestRunLateEvents(t *testing.T) {
	f, g := &fakeSIEM{}, &fakeSIEM{}
	e := kindEnv(t, window(f, "datadog", 18*time.Hour), window(g, "no_window", 0))
	late, ontime := e.moduleSink(t, "datadog", "ocsf", nil), e.moduleSink(t, "no_window", "ocsf", nil)
	ids := e.events(t, acts("member.invite", "team.create", "team.delete")...)
	old, recent := e.age(t, ids[0], 19*time.Hour), e.age(t, ids[1], time.Hour)
	edge := e.age(t, ids[2], 18*time.Hour-5*time.Second) // inside the window, not by the 15 s delivery Timeout
	readWant(t, e.pool, e.org, StreamAudit, 3)

	start := time.Now()
	require.NoError(t, e.runUntil(t, late, func(error) bool { return len(f.got()) > 0 }))
	require.NoError(t, e.runUntil(t, ontime, func(error) bool { return len(g.got()) > 0 }))
	got, want := f.got()[0].recs, g.got()[0].recs
	require.Len(t, got, 3)
	assert.True(t, got[0].Late)
	assert.WithinRange(t, got[0].Time, start, time.Now(), "a late event goes with the delivery time")
	assert.Equal(t, old, got[0].OriginalTime.UTC())
	assert.False(t, got[1].Late)
	assert.Equal(t, recent, got[1].Time.UTC())
	assert.True(t, got[2].Late, "late once the delivery Timeout is counted")
	assert.Equal(t, edge, got[2].OriginalTime.UTC())
	assert.False(t, want[0].Late, "no window: never late")
	for i := range got {
		assert.Equal(t, want[i].Body, got[i].Body, "the body is byte for byte the body without the window")
	}
	assert.Equal(t, e.state(t, ontime).Chain, e.state(t, late).Chain, "the chain is the one without the window")
	assert.Equal(t, 2, e.scrapeLate(t, late))
	assert.Zero(t, e.scrapeLate(t, ontime))
}

func TestRunLateRecomputedOnRetry(t *testing.T) {
	f := &fakeSIEM{}
	f.answer(errors.New("fake: status 500"))
	e := kindEnv(t, window(f, "datadog", 18*time.Hour))
	sink := e.moduleSink(t, "datadog", "native", nil)
	e.age(t, e.event(t, "member.invite"), 17*time.Hour)
	readWant(t, e.pool, e.org, StreamAudit, 1)
	require.Error(t, e.runUntil(t, sink, func(error) bool { return len(f.got()) > 0 }))
	assert.False(t, f.got()[0].recs[0].Late, "17 h is inside the 18 h window")

	e.deps.Kinds = NewRegistry(append(CoreKinds(), window(f, "datadog", 16*time.Hour))...)
	require.Error(t, Run(t.Context(), e.deps, e.org, sink))
	calls := f.got()
	assert.True(t, calls[len(calls)-1].recs[0].Late, "the window is applied again on every attempt")
}

func TestRunLateNotCountedOnFailure(t *testing.T) {
	f := &fakeSIEM{}
	f.answer(errors.New("fake: status 500"))
	e := kindEnv(t, window(f, "datadog", time.Hour))
	sink := e.moduleSink(t, "datadog", "native", nil)
	ids := e.events(t, acts("member.invite", "team.create", "team.delete")...)
	e.age(t, ids[0], 2*time.Hour)
	e.age(t, ids[1], 3*time.Hour)
	readWant(t, e.pool, e.org, StreamAudit, 3)

	require.Error(t, e.runUntil(t, sink, func(error) bool { return len(f.got()) > 0 }))
	assert.Zero(t, e.scrapeLate(t, sink), "a failed delivery counts nothing")
	f.answer(nil)
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	assert.Equal(t, 2, e.scrapeLate(t, sink), "counted once after the commit")
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	assert.Equal(t, 2, e.scrapeLate(t, sink), "a run with nothing new counts nothing")
}

func TestRunLateNeverDrops(t *testing.T) {
	f := &fakeSIEM{}
	e := kindEnv(t, window(f, "sentinel", 48*time.Hour))
	sink := e.moduleSink(t, "sentinel", "native", nil)
	id := e.event(t, "member.invite")
	e.age(t, id, 30*24*time.Hour)
	readWant(t, e.pool, e.org, StreamAudit, 1)
	before := e.state(t, sink)
	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(f.got()) > 0 }))
	r := f.got()[0].recs
	require.Len(t, r, 1)
	assert.Equal(t, id, r[0].ID)
	assert.True(t, r[0].Late)
	assert.NotEqual(t, before.CursorID, e.state(t, sink).CursorID, "delivered: the cursor moved")
}

func TestCoreKindsNeverLate(t *testing.T) {
	e := kindEnv(t)
	h := newHook(t)
	sink := e.webhookSink(t, h, "native")
	id := e.event(t, "member.invite")
	e.age(t, id, 30*24*time.Hour)
	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(h.all()) > 0 }))
	assert.Equal(t, []uuid.UUID{id}, h.all())
	assert.Zero(t, e.scrapeLate(t, sink), "core kinds have no window (P3)")
}
