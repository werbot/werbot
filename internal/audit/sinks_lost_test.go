package audit_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// loseKey takes the data key of org a away for good.
func (e sinkEnv) loseKey(t *testing.T) {
	t.Helper()
	e.exec(t, "DELETE FROM org_key WHERE org_id = $1", e.a.OrgID)
	e.keys.ForgetAll()
}

// TestLostSinkSecretReplaced: a sink of every kind whose secret can never be
// opened again refuses a change that keeps it and asks for the whole secret. It
// can be disabled, takes a new secret, which then is the only one, and can be
// deleted. The events missed meanwhile go out signed with the new secret alone.
func TestLostSinkSecretReplaced(t *testing.T) {
	e := newKindEnv(t)
	r := newReceiver(t)
	pemOld, _ := clientPEM(t)
	pemNew, _ := clientPEM(t)
	hook := webhook("hook", r.srv.URL)
	otlp := audit.Sink{Name: "otlp", Kind: "otlp", Format: "ocsf", Categories: []string{"audit"},
		Config: export.Config{URL: "http://127.0.0.1:4318"}, Enabled: true}
	syslog := audit.Sink{Name: "syslog", Kind: "syslog", Format: "cef", Categories: []string{"audit"},
		Config: export.Config{Address: "127.0.0.1:6514", TLS: true}, Enabled: true}
	hookNew := export.NewWebhookSecret()
	cases := []struct {
		sink     audit.Sink
		old, new string
		want     any
	}{
		{hook, export.NewWebhookSecret(), hookNew, export.Secret{Current: hookNew}},
		{otlp, `{"a": "old"}`, `{"a": "new"}`, export.Secret{Headers: map[string]string{"a": "new"}}},
		{syslog, pemOld, pemNew, export.Secret{ClientCertPEM: pemNew}},
		{moduleSink("module", `{"n": 1}`), "tok-old", "tok-new", nil},
	}
	ofB, _, err := e.sinks.Create(t.Context(), e.b.Principal(e.b.AdminID), hook, "")
	require.NoError(t, err)
	rowB := e.row(t, ofB.ID)
	for i, c := range cases {
		cases[i].sink, _ = e.create(t, c.sink, c.old)
		_, err := e.sinks.Update(t.Context(), e.admin(), cases[i].sink, "")
		require.NoError(t, err, "positive control")
	}
	hook = cases[0].sink
	e.runUntil(t, hook.ID, r, e.event(t, "member.invite"))
	e.loseKey(t)
	missed := e.event(t, "member.remove")
	require.ErrorIs(t, export.Run(t.Context(), e.deps, e.a.OrgID, hook.ID), export.ErrSecret)

	for _, c := range cases {
		sealed := e.row(t, c.sink.ID).Ciphertext
		_, err := e.sinks.Update(t.Context(), e.admin(), c.sink, "")
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, c.sink.Name)
		require.ErrorContains(t, apperr.ToConnect(err), "enter the whole secret again", c.sink.Name)
		off := c.sink
		off.Enabled = false
		got, err := e.sinks.Update(t.Context(), e.admin(), off, "")
		require.NoError(t, err, c.sink.Name)
		assert.False(t, got.Enabled)
		assert.Equal(t, sealed, e.row(t, c.sink.ID).Ciphertext)
	}
	for _, c := range cases {
		got, err := e.sinks.Update(t.Context(), e.admin(), c.sink, c.new)
		require.NoError(t, err, c.sink.Name)
		assert.True(t, got.Enabled)
		if c.want == nil {
			assert.Equal(t, c.new, string(e.plain(t, c.sink.ID)))
			continue
		}
		assert.Equal(t, c.want, e.secret(t, c.sink.ID), "no trace of the lost secret")
	}
	e.runUntil(t, hook.ID, r, missed)
	signedBy(t, r.deliveries()[len(r.deliveries())-1], hookNew)

	e.loseKey(t)
	for _, c := range cases {
		require.NoError(t, e.sinks.Delete(t.Context(), e.admin(), c.sink.ID), c.sink.Name)
	}
	assert.Equal(t, rowB, e.row(t, ofB.ID))
}

// TestSinkUpdateKeepsReseal: a stored secret sealed again while an update that
// keeps it runs stays as sealed last, and a new secret still replaces it.
func TestSinkUpdateKeepsReseal(t *testing.T) {
	e := newKindEnv(t)
	var id uuid.UUID
	during := func() {}
	kind := (&fakeKind{}).kind("fake_siem", "ocsf")
	kind.Validate = func(json.RawMessage, []byte) error { // after the read, before the write
		during()
		return nil
	}
	e.sinks = audit.NewSinks(e.pool, e.keys, audit.Formats("test"), export.NewRegistry(kind), grantOf(&sdk.Grant{Enforce: true, Configure: true}))
	s, _ := e.create(t, moduleSink("siem", `{"n": 1}`), "tok-raw")
	id = s.ID
	ofB, _, err := e.sinks.Create(t.Context(), e.b.Principal(e.b.AdminID), moduleSink("siem", `{"n": 1}`), "tok-b")
	require.NoError(t, err)
	rowB := e.row(t, ofB.ID)
	first := e.row(t, id)
	e.toInstallationKey(t, id)

	during = func() {
		e.exec(t, "UPDATE audit_sink SET secret_ciphertext = $1, key_id = $2 WHERE id = $3", first.Ciphertext, first.KeyID, id)
	}
	s.Name = "renamed"
	got, err := e.sinks.Update(t.Context(), e.admin(), s, "")
	require.NoError(t, err)
	assert.Equal(t, "renamed", got.Name)
	assert.Equal(t, first, e.row(t, id))

	_, err = e.sinks.Update(t.Context(), e.admin(), s, "tok-new")
	require.NoError(t, err)
	assert.Equal(t, "tok-new", string(e.plain(t, id)))
	assert.Equal(t, rowB, e.row(t, ofB.ID))
}
