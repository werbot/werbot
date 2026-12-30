package modules

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

func TestWorkerSnoozesWithoutGrant(t *testing.T) {
	g := unlicense
	calls := 0
	m := &module{host: &Host{cfg: Config{Grant: func(f string) (bool, bool) { return g.fn(f) }}},
		m: sdk.Module{Name: "bg", Features: []sdk.Feature{sdk.FeatureSAML}}}
	w := &moduleWorker{m: m, fn: func(context.Context, json.RawMessage) error { calls++; return nil }}
	job := &river.Job[moduleArgs]{Args: moduleArgs{raw: json.RawMessage(`{}`)}}

	g = granted
	require.NoError(t, w.Work(t.Context(), job), "positive control: granted")
	assert.Equal(t, 1, calls)

	g = unlicense
	var snooze *river.JobSnoozeError
	require.ErrorAs(t, w.Work(t.Context(), job), &snooze)
	assert.Equal(t, time.Minute, snooze.Duration)
	assert.Equal(t, 1, calls, "module code not run")
}

func TestRegistrationOnlyInInit(t *testing.T) {
	var h sdk.Host
	noop := func(context.Context, json.RawMessage) error { return nil }
	mod := sdk.Module{Name: "bg", Init: func(_ context.Context, host sdk.Host) error {
		h = host
		assert.PanicsWithValue(t, `sdk: job kind "other.x" must start with "bg."`, func() { host.Jobs().AddWorker("other.x", noop) })
		assert.PanicsWithValue(t, `sdk: job kind "bg" must start with "bg."`, func() { host.Jobs().Periodic("bg", time.Second, nil) })
		assert.PanicsWithValue(t, `sdk: periodic job "bg.x" must run at most once a second`, func() { host.Jobs().Periodic("bg.x", time.Millisecond, nil) })
		assert.PanicsWithValue(t, `sdk: invalid leader name "Main"`, func() { host.Leader("Main") })
		host.Jobs().AddWorker("bg.x", noop) // positive control
		return nil
	}}
	require.NoError(t, New(Config{Grant: unlicense.fn, Mutating: map[string]bool{}, Subscribe: func(string, string, func(context.Context, string)) {}},
		[]sdk.Module{mod}).Init(t.Context(), http.NewServeMux(), river.NewWorkers()))
	require.NotNil(t, h)

	for name, call := range map[string]func(){
		"AddWorker":        func() { h.Jobs().AddWorker("bg.y", noop) },
		"AddCleanupWorker": func() { h.Jobs().AddCleanupWorker("bg.y", noop) },
		"Periodic":         func() { h.Jobs().Periodic("bg.y", time.Second, nil) },
		"Leader.Run":       func() { h.Leader("main").Run(t.Context(), func(context.Context) error { return nil }) },
		"Subscribe":        func() { h.Subscribe("werbot_x", func(context.Context, string) {}) },
		"OnLicenseChange":  func() { h.OnLicenseChange(func(context.Context) {}) },
	} {
		assert.PanicsWithValue(t, "sdk: "+name+" called outside Init", call, name)
	}
	err := h.Jobs().Insert(t.Context(), nil, "other.x", nil, sdk.InsertOpts{})
	assert.EqualError(t, err, `sdk: job kind "other.x" must start with "bg."`)
}
