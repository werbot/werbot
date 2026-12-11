package audit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

// kindCall is what a fake kind got: config and secret, and for Deliver the
// time its context had left and the record count.
type kindCall struct {
	config, secret []byte
	format         string
	left           time.Duration
	records        int
}

// fakeKind backs module sink kinds of feature siem with a 5 min Timeout.
// Validate refuses a config holding "bad"; Deliver answers fail.
type fakeKind struct {
	mu                   sync.Mutex
	validated, delivered []kindCall
	fail                 error
}

func (f *fakeKind) kind(name string, formats ...string) sdk.AuditSinkKind {
	return sdk.AuditSinkKind{Kind: name, Feature: "siem", Formats: formats, Timeout: 5 * time.Minute,
		Validate: func(config json.RawMessage, secret []byte) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.validated = append(f.validated, kindCall{config: config, secret: secret})
			if bytes.Contains(config, []byte("bad")) {
				return errors.New("bad dcr")
			}
			return nil
		},
		Deliver: func(ctx context.Context, sc sdkaudit.SinkConfig, recs []sdkaudit.Record) error {
			deadline, _ := ctx.Deadline()
			f.mu.Lock()
			defer f.mu.Unlock()
			f.delivered = append(f.delivered, kindCall{config: sc.Config, secret: sc.Secret, format: sc.Format, left: time.Until(deadline), records: len(recs)})
			return f.fail
		}}
}

func (f *fakeKind) last(calls *[]kindCall) kindCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(*calls) == 0 {
		return kindCall{}
	}
	return (*calls)[len(*calls)-1]
}

// kindEnv is a sinkEnv whose registry adds the module kinds fake_siem
// (ocsf, native) and qradar (leef), both granted by *grant.
type kindEnv struct {
	sinkEnv
	fake  *fakeKind
	grant *sdk.Grant
}

func newKindEnv(t *testing.T) kindEnv {
	t.Helper()
	e := newSinkEnv(t)
	f, g := &fakeKind{}, &sdk.Grant{Enforce: true, Configure: true}
	kinds := export.NewRegistry(append(export.CoreKinds(), f.kind("fake_siem", "ocsf", "native"), f.kind("qradar", "leef"))...)
	license := func(sdk.Feature) sdk.Grant { return *g }
	e.sinks = audit.NewSinks(e.pool, e.box, audit.Formats("test"), kinds, license)
	e.deps.Kinds, e.deps.License = kinds, license
	return kindEnv{sinkEnv: e, fake: f, grant: g}
}

// moduleSink is a fake_siem sink of the audit category configured by config.
func moduleSink(name, config string) audit.Sink {
	return audit.Sink{Name: name, Kind: "fake_siem", Format: "ocsf", Categories: []string{"audit"},
		ConfigJSON: json.RawMessage(config), Enabled: true}
}

// refused asserts err is InvalidArgument with text.
func refused(t *testing.T, err error, text, name string) {
	t.Helper()
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	assert.Contains(t, err.Error(), text, name)
}

func TestListSinkKinds(t *testing.T) {
	e := newKindEnv(t)
	type kind struct {
		Kind    string
		Formats []string
		Feature sdk.Feature
	}
	var got []kind
	for _, k := range e.sinks.ListSinkKinds() {
		got = append(got, kind{k.Kind, k.Formats, k.Feature})
	}
	assert.Equal(t, []kind{{"fake_siem", []string{"ocsf", "native"}, "siem"}, {"otlp", []string{"ocsf", "native"}, ""},
		{"qradar", []string{"leef"}, "siem"}, {"syslog", []string{"ocsf", "native", "cef"}, ""}, {"webhook", []string{"ocsf", "native"}, ""}}, got)
	*e.grant = sdk.Grant{}
	assert.Len(t, e.sinks.ListSinkKinds(), 5, "every kind whatever the grant")
}

func TestCreateSinkUnknownKind(t *testing.T) {
	e := newKindEnv(t)
	in := moduleSink("kafka", `{}`)
	in.Kind = "kafka"
	_, _, err := e.sinks.Create(t.Context(), e.admin(), in, "")
	refused(t, err, "unknown sink kind", "kafka")
	assert.Empty(t, e.audits(t, "audit_sink.create"))
}

func TestCreateSinkFormatByKind(t *testing.T) {
	e := newKindEnv(t)
	qradar := moduleSink("q", `{}`)
	qradar.Kind = "qradar"
	for name, c := range map[string]struct {
		in   audit.Sink
		text string
	}{
		"webhook cef":  {func() audit.Sink { s := webhook("w", "https://h.example.com"); s.Format = "cef"; return s }(), "cef format requires syslog"},
		"webhook leef": {func() audit.Sink { s := webhook("w", "https://h.example.com"); s.Format = "leef"; return s }(), "leef format requires qradar"},
		"qradar ocsf":  {qradar, "format ocsf is not supported by sink kind qradar"},
	} {
		_, _, err := e.sinks.Create(t.Context(), e.admin(), c.in, "")
		refused(t, err, c.text, name)
	}
	qradar.Format = "leef"
	_, _, err := e.sinks.Create(t.Context(), e.admin(), qradar, "")
	require.NoError(t, err)
}

// TestCreateModuleSink: config_json is stored compacted as the config and
// the secret as its raw bytes, sealed; Validate gets both; the audit has the
// phase 3 keys only.
func TestCreateModuleSink(t *testing.T) {
	e := newKindEnv(t)
	s, generated, err := e.sinks.Create(t.Context(), e.admin(), moduleSink("siem", `{ "url": "https://siem.example.test", "n": 1 }`), "tok-s3cret")
	require.NoError(t, err)
	assert.Empty(t, generated)
	assert.True(t, s.HasSecret)
	assert.Equal(t, export.Config{}, s.Config)
	assert.JSONEq(t, `{"url": "https://siem.example.test", "n": 1}`, string(s.ConfigJSON))
	v := e.fake.last(&e.fake.validated)
	assert.Equal(t, `{"url":"https://siem.example.test","n":1}`, string(v.config))
	assert.Equal(t, "tok-s3cret", string(v.secret))

	r := e.row(t, s.ID)
	require.NotNil(t, r.KeyID)
	assert.NotContains(t, string(r.Ciphertext), "s3cret")
	plain, err := e.box.Open(r.Ciphertext, *r.KeyID)
	require.NoError(t, err)
	assert.Equal(t, "tok-s3cret", string(plain), "the raw secret, not export.Secret JSON")
	var stored string
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT config::text FROM audit_sink WHERE id = $1", s.ID).Scan(&stored))
	assert.JSONEq(t, `{"url": "https://siem.example.test", "n": 1}`, stored)
	assert.Equal(t, []map[string]any{{"name": "siem", "kind": "fake_siem", "format": "ocsf", "categories": []any{"audit"}}},
		e.audits(t, "audit_sink.create"))

	withConfig := func(in audit.Sink) audit.Sink { in.Config.Address = "h.example.test:6514"; return in }
	withJSON := func(in audit.Sink) audit.Sink { in.ConfigJSON = json.RawMessage(`{}`); return in }
	for name, c := range map[string]struct {
		in   audit.Sink
		text string
	}{
		"validate":         {moduleSink("x", `{"dcr": "bad"}`), "bad dcr"},
		"webhook json":     {withJSON(webhook("x", "https://h.example.com")), "config_json is only for module sink kinds"},
		"module config":    {withConfig(moduleSink("x", `{}`)), "config is only for webhook, syslog and otlp"},
		"not an object":    {moduleSink("x", `[1]`), "config_json must be a JSON object"},
		"null":             {moduleSink("x", `null`), "config_json must be a JSON object"},
		"empty":            {moduleSink("x", ``), "config_json must be a JSON object"},
		"not json":         {moduleSink("x", `{"a":`), "config_json must be a JSON object"},
		"over 16384 bytes": {moduleSink("x", `{"a":"`+string(bytes.Repeat([]byte("a"), 16380))+`"}`), "config_json must be a JSON object"},
	} {
		_, _, err := e.sinks.Create(t.Context(), e.admin(), c.in, "tok-s3cret")
		refused(t, err, c.text, name)
		assert.NotContains(t, err.Error(), "s3cret", name)
	}
	assert.Len(t, e.audits(t, "audit_sink.create"), 1, "nothing refused was stored")
}

// TestUpdateModuleSinkKeepsSecret (Ruling G3): an empty secret keeps the
// stored one as sealed while config_json means the same; a changed
// config_json needs the secret again.
func TestUpdateModuleSinkKeepsSecret(t *testing.T) {
	e := newKindEnv(t)
	s, _, err := e.sinks.Create(t.Context(), e.admin(), moduleSink("siem", `{"url": "https://a.example.test", "n": 1}`), "tok-old")
	require.NoError(t, err)
	before := e.row(t, s.ID)
	same := s
	same.ConfigJSON = json.RawMessage(`{"n":1,"url":"https://a.example.test"}`)
	same.Categories = []string{"audit", "sessions"}
	got, err := e.sinks.Update(t.Context(), e.admin(), same, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"audit", "sessions"}, got.Categories)
	assert.Equal(t, "tok-old", string(e.fake.last(&e.fake.validated).secret), "Validate gets the stored secret")
	assert.Equal(t, before.Ciphertext, e.row(t, s.ID).Ciphertext, "the sealed secret is kept")
	moved := s
	moved.ConfigJSON = json.RawMessage(`{"url": "https://b.example.test", "n": 1}`)
	_, err = e.sinks.Update(t.Context(), e.admin(), moved, "")
	refused(t, err, "changing the config needs the secret again", "moved")
	_, err = e.sinks.Update(t.Context(), e.admin(), moved, "tok-new")
	require.NoError(t, err)
	plain, err := e.box.Open(e.row(t, s.ID).Ciphertext, *e.row(t, s.ID).KeyID)
	require.NoError(t, err)
	assert.Equal(t, "tok-new", string(plain))
	updates := e.audits(t, "audit_sink.update")
	require.Len(t, updates, 2)
	assert.Equal(t, false, updates[0]["secret_rotated"])
	assert.Equal(t, true, updates[1]["secret_rotated"])
	assert.NotContains(t, updates[1], "config_json")

	bare, _, err := e.sinks.Create(t.Context(), e.admin(), moduleSink("bare", `{"url": "https://a.example.test"}`), "")
	require.NoError(t, err)
	bare.ConfigJSON = json.RawMessage(`{"url": "https://b.example.test"}`)
	_, err = e.sinks.Update(t.Context(), e.admin(), bare, "")
	require.NoError(t, err, "no stored secret: nothing to resend")
	bare.Kind = "qradar"
	_, err = e.sinks.Update(t.Context(), e.admin(), bare, "")
	refused(t, err, "sink kind cannot change", "kind")
}

// TestUnknownKindSinkCleanup (C16): a sink whose kind left the registry is
// listed with its config_json and can be deleted; nothing else.
func TestUnknownKindSinkCleanup(t *testing.T) {
	e := newKindEnv(t)
	_, err := e.pool.Exec(t.Context(), `INSERT INTO audit_sink (org_id, name, kind, format, categories, config)
		VALUES ($1, 'gone', 'gone_siem', 'ocsf', '{audit}', '{"x": 1}')`, e.a.OrgID)
	require.NoError(t, err)
	list, err := e.sinks.List(t.Context(), e.admin())
	require.NoError(t, err)
	require.Len(t, list, 1)
	s := list[0]
	assert.Equal(t, "gone_siem", s.Kind)
	assert.JSONEq(t, `{"x": 1}`, string(s.ConfigJSON))
	assert.Equal(t, export.Config{}, s.Config)

	_, err = e.sinks.Update(t.Context(), e.admin(), s, "")
	refused(t, err, "unknown sink kind", "update")
	_, err = e.sinks.Reset(t.Context(), e.admin(), s.ID, time.Now())
	refused(t, err, "unknown sink kind", "reset")
	failure, err := e.sinks.Test(t.Context(), e.admin(), s.ID)
	require.NoError(t, err)
	assert.Equal(t, "unknown sink kind", failure)
	require.NoError(t, e.sinks.Delete(t.Context(), e.admin(), s.ID))
	list, err = e.sinks.List(t.Context(), e.admin())
	require.NoError(t, err)
	assert.Empty(t, list)
}

// TestTestModuleSink: Test hands the kind one record with its stored config
// and secret within min(Timeout, 60 s); the cursor stays.
func TestTestModuleSink(t *testing.T) {
	e := newKindEnv(t)
	s, _, err := e.sinks.Create(t.Context(), e.admin(), moduleSink("siem", `{"url": "https://siem.example.test"}`), "tok-s3cret")
	require.NoError(t, err)
	before := e.row(t, s.ID)
	failure, err := e.sinks.Test(t.Context(), e.admin(), s.ID)
	require.NoError(t, err)
	assert.Empty(t, failure)
	d := e.fake.last(&e.fake.delivered)
	assert.Equal(t, 1, d.records)
	assert.Equal(t, "tok-s3cret", string(d.secret))
	assert.Equal(t, "ocsf", d.format, "the stored format")
	assert.JSONEq(t, `{"url": "https://siem.example.test"}`, string(d.config))
	assert.LessOrEqual(t, d.left, time.Minute, "bounded by 60 s, not the kind's 5 min")
	assert.Greater(t, d.left, 50*time.Second)
	assert.Equal(t, before, e.row(t, s.ID), "the cursor and chain stay")

	e.fake.fail = errors.New("siem refused")
	failure, err = e.sinks.Test(t.Context(), e.admin(), s.ID)
	require.NoError(t, err)
	assert.Equal(t, "siem refused", failure)
}

func TestModuleSinkConfigJSONRoundTrip(t *testing.T) {
	e := newKindEnv(t)
	const config = `{"site": "uk1.datadoghq.example.test", "tags": ["a", "b"], "nested": {"on": true}}`
	_, _, err := e.sinks.Create(t.Context(), e.admin(), moduleSink("dd", config), "")
	require.NoError(t, err)
	list, err := e.sinks.List(t.Context(), e.admin())
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.JSONEq(t, config, string(list[0].ConfigJSON))
	assert.Equal(t, export.Config{}, list[0].Config)
	assert.False(t, list[0].HasSecret)
}
