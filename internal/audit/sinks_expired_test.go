package audit_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// expired asserts err is FailedPrecondition "license expired".
func expired(t *testing.T, err error, name string) {
	t.Helper()
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, name)
	assert.Contains(t, err.Error(), "license expired", name)
}

// TestExpiredLicenseDisableOrDelete (Ruling L-a): with an expired license a
// module sink can be disabled (an Update that changes nothing else) or
// deleted; every other change stays frozen, Test still works.
func TestExpiredLicenseDisableOrDelete(t *testing.T) {
	e := newKindEnv(t)
	ctx := t.Context()
	mod := moduleSink("siem", `{"url": "https://siem.example.test", "n": 1}`)
	_, _, err := e.sinks.Create(ctx, e.admin(), mod, "tok-s3cret")
	require.NoError(t, err)
	_, _, err = e.sinks.Create(ctx, e.admin(), moduleSink("other", `{"url": "https://other.example.test"}`), "")
	require.NoError(t, err)
	list, err := e.sinks.List(ctx, e.admin())
	require.NoError(t, err)
	require.Len(t, list, 2)
	other, s := list[0], list[1]
	off := func(edit func(*audit.Sink)) audit.Sink {
		in := s
		in.Enabled = false
		edit(&in)
		return in
	}
	*e.grant = sdk.Grant{}
	_, err = e.sinks.Update(ctx, e.admin(), off(func(*audit.Sink) {}), "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "not licensed: disabling is refused too")
	*e.grant = sdk.Grant{Enforce: true}
	for name, c := range map[string]struct {
		in     audit.Sink
		secret string
	}{
		"unchanged":       {func() audit.Sink { in := s; return in }(), ""},
		"renamed":         {off(func(in *audit.Sink) { in.Name = "siem-2" }), ""},
		"format":          {off(func(in *audit.Sink) { in.Format = "native" }), ""},
		"categories":      {off(func(in *audit.Sink) { in.Categories = []string{"audit", "sessions"} }), ""},
		"config":          {off(func(in *audit.Sink) { in.ConfigJSON = json.RawMessage(`{"url": "https://b.example.test", "n": 1}`) }), ""},
		"secret":          {off(func(*audit.Sink) {}), "tok-new"},
		"core config set": {off(func(in *audit.Sink) { in.Config.URL = "https://x.example.test" }), ""},
	} {
		_, err := e.sinks.Update(ctx, e.admin(), c.in, c.secret)
		expired(t, err, name)
	}
	before := e.row(t, s.ID)

	// key order and spacing of config_json do not count as a change
	got, err := e.sinks.Update(ctx, e.admin(), off(func(in *audit.Sink) { in.ConfigJSON = json.RawMessage(`{"n":1,"url":"https://siem.example.test"}`) }), "")
	require.NoError(t, err, "disable only")
	assert.False(t, got.Enabled)
	assert.Equal(t, before.Ciphertext, e.row(t, s.ID).Ciphertext, "the secret is kept")
	updates := e.audits(t, "audit_sink.update")
	require.Len(t, updates, 1)
	assert.Equal(t, false, updates[0]["enabled"])

	_, err = e.sinks.Update(ctx, e.admin(), got, "")
	expired(t, err, "unchanged while disabled")
	got.Enabled = true
	_, err = e.sinks.Update(ctx, e.admin(), got, "")
	expired(t, err, "enable")
	_, err = e.sinks.Reset(ctx, e.admin(), s.ID, time.Now())
	expired(t, err, "reset")
	_, _, err = e.sinks.Create(ctx, e.admin(), moduleSink("new", `{}`), "")
	expired(t, err, "create")
	failure, err := e.sinks.Test(ctx, e.admin(), s.ID)
	require.NoError(t, err, "test")
	assert.Empty(t, failure)

	require.NoError(t, e.sinks.Delete(ctx, e.admin(), other.ID), "delete")
	assert.Equal(t, []map[string]any{{"name": "other"}}, e.audits(t, "audit_sink.delete"))
	list, err = e.sinks.List(ctx, e.admin())
	require.NoError(t, err)
	assert.Len(t, list, 1)
}
