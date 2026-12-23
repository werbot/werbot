package export

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

// fakeSIEM records every Deliver of its kinds and answers err.
type fakeSIEM struct {
	mu    sync.Mutex
	calls []fakeCall
	err   error
}

// fakeCall is one Deliver: its config, records and the time left on ctx.
type fakeCall struct {
	cfg  sdkaudit.SinkConfig
	recs []sdkaudit.Record
	left time.Duration
}

// kind is a module kind of feature siem delivering to f; edit changes it.
func (f *fakeSIEM) kind(name string, edit func(*sdk.AuditSinkKind)) sdk.AuditSinkKind {
	k := sdk.AuditSinkKind{Kind: name, Feature: sdk.FeatureSIEM, Formats: []string{"ocsf", "native"},
		Validate: func(json.RawMessage, []byte) error { return nil },
		Deliver: func(ctx context.Context, cfg sdkaudit.SinkConfig, recs []sdkaudit.Record) error {
			deadline, _ := ctx.Deadline()
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, fakeCall{cfg: cfg, recs: slices.Clone(recs), left: time.Until(deadline)})
			return f.err
		}}
	if edit != nil {
		edit(&k)
	}
	return k
}

func (f *fakeSIEM) got() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeSIEM) answer(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// sizes is the number of records of each call.
func sizes(calls []fakeCall) []int {
	out := make([]int, len(calls))
	for i, c := range calls {
		out[i] = len(c.recs)
	}
	return out
}

// kindEnv is a runEnv with the core kinds plus kinds, every feature
// granted and a metrics registry.
func kindEnv(t *testing.T, kinds ...sdk.AuditSinkKind) *runEnv {
	t.Helper()
	e := newRunEnv(t)
	e.deps.Kinds = NewRegistry(append(CoreKinds(), kinds...)...)
	e.deps.License = grantAll
	e.deps.Metrics = metrics.NewRegistry()
	return e
}

// moduleSink adds a sink of a module kind: config is the config_json
// object, secret the raw bytes sealed.
func (e *runEnv) moduleSink(t *testing.T, kind, format string, secret []byte) uuid.UUID {
	t.Helper()
	ct, kid, err := e.deps.Keys.Seal(t.Context(), e.org, secret)
	require.NoError(t, err)
	return e.insertSink(t, kind, format, []string{"audit", "sessions"}, []byte(`{"endpoint":"https://siem.example.test"}`), ct, &kid)
}

// scrapeLate is werbot_audit_sink_late_total of sink in e's registry.
func (e *runEnv) scrapeLate(t *testing.T, sink uuid.UUID) int {
	t.Helper()
	rec := httptest.NewRecorder()
	e.deps.Metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	m := regexp.MustCompile(LateMetric + `\{sink="` + sink.String() + `"\} (\d+)`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	require.NoError(t, err)
	return n
}

func TestRunUnknownKind(t *testing.T) {
	f := &fakeSIEM{}
	e := kindEnv(t)
	sink := e.moduleSink(t, "splunk_hec", "ocsf", []byte("hec-t0ken"))
	ids := e.events(t, acts("member.invite", "team.create")...)
	readWant(t, e.pool, e.org, StreamAudit, 2)
	before := e.state(t, sink)

	require.EqualError(t, Run(t.Context(), e.deps, e.org, sink), "unknown sink kind")
	s := e.state(t, sink)
	require.NotNil(t, s.LastError)
	assert.Equal(t, "unknown sink kind", *s.LastError)
	assert.NotNil(t, s.FailingSince)
	assert.Equal(t, before.CursorXID, s.CursorXID)
	assert.Equal(t, before.CursorID, s.CursorID)
	assert.Equal(t, before.Chain, s.Chain)

	e.deps.Kinds = NewRegistry(append(CoreKinds(), f.kind("splunk_hec", nil))...)
	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(f.got()) > 0 }))
	assert.Equal(t, ids, recIDs(f.got()[0].recs), "delivered from the same position")
	s = e.state(t, sink)
	assert.Nil(t, s.FailingSince)
	assert.NotEqual(t, before.CursorID, s.CursorID)
}

// TestRunValidateRefuses: a stored config the kind refuses fails the run
// with the kind's text before any event is read, with events pending or
// none; Deliver is never called and the cursor stays.
func TestRunValidateRefuses(t *testing.T) {
	for name, events := range map[string]int{"pending": 2, "none": 0} {
		f := &fakeSIEM{}
		e := kindEnv(t, f.kind("fake_siem", func(k *sdk.AuditSinkKind) {
			k.Validate = func(json.RawMessage, []byte) error { return errors.New("dcr is required") }
		}))
		sink := e.moduleSink(t, "fake_siem", "ocsf", nil)
		if events > 0 {
			e.events(t, acts("member.invite", "team.create")...)
			readWant(t, e.pool, e.org, StreamAudit, events)
		}
		before := e.state(t, sink)

		require.EqualError(t, Run(t.Context(), e.deps, e.org, sink), "dcr is required", name)
		assert.Empty(t, f.got(), name)
		s := e.state(t, sink)
		require.NotNil(t, s.LastError, name)
		assert.Equal(t, "dcr is required", *s.LastError, name)
		assert.NotNil(t, s.FailingSince, name)
		assert.Equal(t, before.CursorXID, s.CursorXID, name)
		assert.Equal(t, before.CursorID, s.CursorID, name)
	}
}

// jobCtx tells its reader a deadline and never ends, so a stall of the test
// database cannot use up the time of the job.
type jobCtx struct {
	context.Context
	deadline time.Time
}

func (c *jobCtx) Deadline() (time.Time, bool) { return c.deadline, true }

// TestRunLeavesBatchWithoutTime: a batch starts only while the job's
// deadline leaves the kind's Timeout; the rest waits for the next run, with
// no error and the cursor after the delivered batch.
func TestRunLeavesBatchWithoutTime(t *testing.T) {
	const timeout = 5 * time.Minute
	job := &jobCtx{Context: t.Context(), deadline: time.Now().Add(timeout + time.Minute)}
	f := &fakeSIEM{}
	e := kindEnv(t, f.kind("slow_siem", func(k *sdk.AuditSinkKind) {
		k.MaxBatch, k.Timeout = 1, timeout
		deliver := k.Deliver
		k.Deliver = func(ctx context.Context, cfg sdkaudit.SinkConfig, recs []sdkaudit.Record) error {
			job.deadline = time.Now().Add(timeout - time.Minute) // as after a slow delivery
			return deliver(ctx, cfg, recs)
		}
	}))
	sink := e.moduleSink(t, "slow_siem", "native", nil)
	ids := e.events(t, acts("member.invite", "team.create")...)
	readWant(t, e.pool, e.org, StreamAudit, 2)
	start := time.Now()
	require.NoError(t, Run(job, e.deps, e.org, sink))
	assert.Less(t, time.Since(start), runBudget, "the run ends, it does not ask again until its budget is spent")
	require.Equal(t, []int{1}, sizes(f.got()), "4 min left < Timeout 5 min: the second batch waits")
	s := e.state(t, sink)
	assert.Nil(t, s.LastError)
	assert.Nil(t, s.FailingSince)
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	assert.Equal(t, ids, append(recIDs(f.got()[0].recs), recIDs(f.got()[1].recs)...), "the next run continues")
}

func TestRunUnlicensedKind(t *testing.T) {
	f := &fakeSIEM{}
	e := kindEnv(t, f.kind("fake_siem", nil))
	sink := e.moduleSink(t, "fake_siem", "native", []byte("k"))
	e.event(t, "member.invite")
	readWant(t, e.pool, e.org, StreamAudit, 1)
	e.deps.License = func(context.Context, uuid.UUID, sdk.Feature) sdk.Grant { return sdk.Grant{} }
	before := e.state(t, sink)

	require.EqualError(t, Run(t.Context(), e.deps, e.org, sink), "feature not licensed")
	assert.Empty(t, f.got(), "Deliver is never called without a grant")
	s := e.state(t, sink)
	require.NotNil(t, s.LastError)
	assert.Equal(t, "feature not licensed", *s.LastError)
	assert.Equal(t, before.CursorID, s.CursorID)

	e.deps.License = grantAll
	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(f.got()) > 0 }))
	assert.Nil(t, e.state(t, sink).FailingSince)
}

func TestRunExpiredLicenseDelivers(t *testing.T) {
	f := &fakeSIEM{}
	e := kindEnv(t, f.kind("fake_siem", nil))
	e.deps.License = func(context.Context, uuid.UUID, sdk.Feature) sdk.Grant { return sdk.Grant{Enforce: true} }
	sink := e.moduleSink(t, "fake_siem", "native", []byte("k"))
	e.event(t, "member.invite")
	before := e.state(t, sink)
	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(f.got()) > 0 }))
	assert.NotEqual(t, before.CursorID, e.state(t, sink).CursorID, "an expired license keeps delivering")
}

func TestRunCoreKindsIgnoreLicense(t *testing.T) {
	e := kindEnv(t)
	e.deps.License = nil
	h := newHook(t)
	sink := e.webhookSink(t, h, "native")
	id := e.event(t, "member.invite")
	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(h.all()) > 0 }))
	assert.Equal(t, []uuid.UUID{id}, h.all())
}

func TestRunKindBatchLimits(t *testing.T) {
	f, g := &fakeSIEM{}, &fakeSIEM{}
	e := kindEnv(t, f.kind("by_count", func(k *sdk.AuditSinkKind) { k.MaxBatch = 2 }),
		g.kind("by_bytes", func(k *sdk.AuditSinkKind) { k.MaxBatchBytes = 100 }))
	e.deps.Formats["native"] = func(n Native, _ *Chain) (Record, error) { return NewRecord(n, "x", 1, make([]byte, 60)), nil }
	count, bytes := e.moduleSink(t, "by_count", "native", nil), e.moduleSink(t, "by_bytes", "native", nil)
	e.events(t, acts("member.invite", "team.create", "team.delete", "member.remove", "ssh_key.add")...)
	readWant(t, e.pool, e.org, StreamAudit, 5)
	require.NoError(t, e.runUntil(t, count, func(error) bool { return slices.Equal(sizes(f.got()), []int{2, 2, 1}) }))
	require.NoError(t, e.runUntil(t, bytes, func(error) bool { return slices.Equal(sizes(g.got()), []int{1, 1, 1, 1, 1}) }))
}

func TestRunPassesSinkConfig(t *testing.T) {
	f := &fakeSIEM{}
	e := kindEnv(t, f.kind("fake_siem", nil))
	sink := e.moduleSink(t, "fake_siem", "native", []byte("api-k3y"))
	id := e.event(t, "member.invite")
	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(f.got()) > 0 }))
	c := f.got()[0]
	assert.Equal(t, sink, c.cfg.ID)
	assert.JSONEq(t, `{"endpoint":"https://siem.example.test"}`, string(c.cfg.Config))
	assert.Equal(t, []byte("api-k3y"), c.cfg.Secret, "the opened secret")
	assert.Equal(t, "native", c.cfg.Format, "the stored format")
	require.Len(t, c.recs, 1)
	r := c.recs[0]
	assert.Equal(t, id, r.ID)
	assert.Equal(t, e.org, r.OrgID)
	assert.Equal(t, "audit", r.Category)
	assert.Equal(t, "member.invite", r.Action)
	assert.Equal(t, "member.invite", r.Class)
}

func TestRunRetryAfterFromModuleKind(t *testing.T) {
	f := &fakeSIEM{}
	f.answer(&sdkaudit.RetryAfterError{After: 30 * time.Second})
	e := kindEnv(t, f.kind("fake_siem", nil))
	sink := e.moduleSink(t, "fake_siem", "native", nil)
	e.event(t, "member.invite")
	err := e.runUntil(t, sink, func(error) bool { return len(f.got()) > 0 })
	snooze, ok := errors.AsType[*river.JobSnoozeError](snoozeOn(err))
	require.True(t, ok, "err = %v", err)
	assert.Equal(t, 30*time.Second, snooze.Duration)
	s := e.state(t, sink)
	require.NotNil(t, s.LastError)
	assert.Equal(t, "sink asked to retry after 30s", *s.LastError)
}

func TestRunKindTimeout(t *testing.T) {
	f, g := &fakeSIEM{}, &fakeSIEM{}
	e := kindEnv(t, f.kind("slow_siem", func(k *sdk.AuditSinkKind) { k.Timeout = 90 * time.Second }), g.kind("plain_siem", nil))
	slow, plain := e.moduleSink(t, "slow_siem", "native", nil), e.moduleSink(t, "plain_siem", "native", nil)
	e.event(t, "member.invite")
	require.NoError(t, e.runUntil(t, slow, func(error) bool { return len(f.got()) > 0 }))
	require.NoError(t, e.runUntil(t, plain, func(error) bool { return len(g.got()) > 0 }))
	assert.InDelta(t, 90*time.Second, f.got()[0].left, float64(5*time.Second), "the kind's Timeout")
	assert.InDelta(t, 15*time.Second, g.got()[0].left, float64(5*time.Second), "Timeout 0 → 15 s, as the core kinds")
}

// recIDs are the ids of recs.
func recIDs(recs []sdkaudit.Record) []uuid.UUID {
	out := make([]uuid.UUID, len(recs))
	for i, r := range recs {
		out[i] = r.ID
	}
	return out
}
