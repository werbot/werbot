package audit_test

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestCreateSink: a webhook without a secret gets a generated whsec_,
// returned once and stored sealed; the cursors start at the current
// snapshot; the audit names the sink without its url or secret.
func TestCreateSink(t *testing.T) {
	e := newSinkEnv(t)
	before := e.xmin(t)
	s, secret := e.create(t, webhook("siem", "https://siem.example.com/hook?token=u-tok"), "")
	after := e.xmin(t)

	assert.Regexp(t, regexp.MustCompile(`^whsec_[A-Za-z0-9+/]{43}=$`), secret)
	assert.True(t, s.HasSecret)
	assert.Equal(t, "siem", s.Name)
	assert.Equal(t, "https://siem.example.com/hook?token=u-tok", s.Config.URL)
	assert.True(t, s.Enabled)
	assert.GreaterOrEqual(t, s.LagSeconds, int64(0))

	r := e.row(t, s.ID)
	require.NotNil(t, r.KeyID)
	if bytes.Contains(r.Ciphertext, []byte(secret)) || bytes.Contains(r.Ciphertext, []byte(secret[6:])) {
		t.Fatal("the stored secret is not sealed")
	}
	assert.Equal(t, secret, e.secret(t, s.ID).Current)
	assert.True(t, before <= r.CursorXID && r.CursorXID <= after, "cursor %d not within [%d, %d]", r.CursorXID, before, after)
	assert.Equal(t, r.CursorXID, r.QueryCursorXID)
	assert.Equal(t, uuid.Nil, r.CursorID)
	assert.Equal(t, uuid.Nil, r.QueryCursorID)
	var createdBy uuid.UUID
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT created_by FROM audit_sink WHERE id = $1", s.ID).Scan(&createdBy))
	assert.Equal(t, e.a.AdminID, createdBy)

	assert.Equal(t, []map[string]any{{"name": "siem", "kind": "webhook", "format": "native", "categories": []any{"audit"}}},
		e.audits(t, "audit_sink.create"))

	otlp, generated := e.create(t, audit.Sink{Name: "collector", Kind: "otlp", Format: "ocsf", Categories: []string{"queries"},
		Config: export.Config{URL: "http://127.0.0.1:4318"}, Enabled: true}, "")
	assert.Empty(t, generated, "only a webhook secret is generated")
	assert.False(t, otlp.HasSecret)
	assert.Nil(t, e.row(t, otlp.ID).KeyID)

	list, err := e.sinks.List(t.Context(), e.admin())
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, []string{"collector", "siem"}, []string{list[0].Name, list[1].Name})
	other, err := e.sinks.List(t.Context(), e.b.Principal(e.b.AdminID))
	require.NoError(t, err)
	assert.Empty(t, other, "another organization sees none")
}

// TestCreateSinkValidation: every refused config is InvalidArgument with a
// fixed text that never holds the secret; a taken name is AlreadyExists.
func TestCreateSinkValidation(t *testing.T) {
	e := newSinkEnv(t)
	short := "whsec_" + "MTIzNDU2Nzg5MDEyMzQ1Ng==" // 16 bytes
	headers := `{"authorization": "Bearer h-s3cret\n"}`
	syslog := func(addr string, tls bool) audit.Sink {
		return audit.Sink{Name: "sys", Kind: "syslog", Format: "cef", Categories: []string{"audit"},
			Config: export.Config{Address: addr, TLS: tls}, Enabled: true}
	}
	otlp := func(url string) audit.Sink {
		return audit.Sink{Name: "otel", Kind: "otlp", Format: "ocsf", Categories: []string{"audit"}, Config: export.Config{URL: url}, Enabled: true}
	}
	withFormat := func(s audit.Sink, f string) audit.Sink { s.Format = f; return s }
	withCA := func(s audit.Sink) audit.Sink { s.Config.CAPEM = "not a pem"; return s }
	for name, c := range map[string]struct {
		in     audit.Sink
		secret string
		text   string
	}{
		"cef webhook":        {withFormat(webhook("w", "https://h.example.com"), "cef"), "", "cef format requires syslog"},
		"webhook userinfo":   {webhook("w", "https://user:pa55@h.example.com/x"), "", "credentials in url are not allowed; use the secret"},
		"otlp userinfo":      {otlp("https://user@h.example.com"), "", "credentials in url are not allowed; use the secret"},
		"http not loopback":  {webhook("w", "http://10.0.0.1/hook"), "", "plain-text sinks are allowed only on a loopback host"},
		"syslog plain":       {syslog("10.0.0.1:514", false), "", "plain-text sinks are allowed only on a loopback host"},
		"no url":             {webhook("w", ""), "", "sink url must be https://host or http:// to a loopback host"},
		"short whsec":        {webhook("w", "https://h.example.com"), short, "sink secret cannot be opened"},
		"syslog no address":  {syslog("", true), "", "syslog address is required"},
		"syslog bad port":    {syslog("h.example.com:99999", true), "", "syslog address port is invalid"},
		"garbage ca_pem":     {withCA(syslog("h.example.com", true)), "", "ca_pem holds no certificate"},
		"bad client cert":    {syslog("h.example.com", true), "-----BEGIN CERTIFICATE-----\nc2VjcmV0\n-----END CERTIFICATE-----", "client certificate is invalid"},
		"client cert no tls": {syslog("127.0.0.1:514", false), "-----BEGIN CERTIFICATE-----", "a client certificate needs tls"},
		"headers not json":   {otlp("https://h.example.com"), "h-s3cret", "headers are invalid"},
		"header value":       {otlp("https://h.example.com"), headers, "headers are invalid"},
	} {
		_, _, err := e.sinks.Create(t.Context(), e.admin(), c.in, c.secret)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		assert.Contains(t, err.Error(), c.text, name)
		if c.secret != "" && (strings.Contains(err.Error(), c.secret) || strings.Contains(err.Error(), "s3cret")) {
			t.Fatal("the secret reached the error")
		}
	}
	assert.Empty(t, e.audits(t, "audit_sink.create"), "nothing refused was stored")

	e.create(t, webhook("dup", "https://h.example.com"), "")
	_, _, err := e.sinks.Create(t.Context(), e.admin(), webhook("dup", "https://h2.example.com"), "")
	require.ErrorIs(t, err, apperr.ErrAlreadyExists)
	_, _, err = e.sinks.Create(t.Context(), e.b.Principal(e.b.AdminID), webhook("dup", "https://h.example.com"), "")
	require.NoError(t, err, "names are per organization")
}

// TestDeleteSink: the row goes, the audit names it, a queued export of it
// finishes without delivering; another org's sink is NotFound.
func TestDeleteSink(t *testing.T) {
	e := newSinkEnv(t)
	r := newReceiver(t)
	s, _ := e.create(t, webhook("gone", r.srv.URL), "")

	err := e.sinks.Delete(t.Context(), e.b.Principal(e.b.AdminID), s.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound)
	require.NoError(t, e.sinks.Delete(t.Context(), e.admin(), s.ID))
	require.ErrorIs(t, e.sinks.Delete(t.Context(), e.admin(), s.ID), apperr.ErrNotFound)

	var n int
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT count(*) FROM audit_sink WHERE id = $1", s.ID).Scan(&n))
	assert.Zero(t, n)
	assert.Equal(t, []map[string]any{{"name": "gone"}}, e.audits(t, "audit_sink.delete"))
	e.event(t, "member.invite")
	require.NoError(t, export.Run(t.Context(), e.deps, e.a.OrgID, s.ID))
	assert.Empty(t, r.deliveries())
}
