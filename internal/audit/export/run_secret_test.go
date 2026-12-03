package export

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunInvalidConfigKeepsCursor: a sink whose secret or config cannot be
// opened delivers nothing and keeps its cursor and chain (fail closed); the
// error is a fixed text.
func TestRunInvalidConfigKeepsCursor(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	kid := e.box.KeyID()
	badSecret := e.insertSink(t, "webhook", "ocsf", []string{"audit"}, []byte(`{"url":"`+h.srv.URL+`"}`),
		[]byte("not a sealed secret, whsec_AAAA"), &kid)
	badCA := e.addSink(t, "webhook", "ocsf", []string{"audit"}, Config{URL: "https://127.0.0.1:1", CAPEM: "garbage"},
		&Secret{Current: NewWebhookSecret()})
	e.event(t, "member.invite")
	readWant(t, e.pool, e.org, StreamAudit, 1)

	for sink, text := range map[uuid.UUID]string{badSecret: "sink secret cannot be opened", badCA: "ca_pem holds no certificate"} {
		before := e.state(t, sink)
		require.EqualError(t, Run(t.Context(), e.deps, e.org, sink), text)
		s := e.state(t, sink)
		assert.Equal(t, before.CursorXID, s.CursorXID)
		assert.Equal(t, before.CursorID, s.CursorID)
		assert.Nil(t, s.Chain)
		require.NotNil(t, s.LastError)
		assert.Equal(t, text, *s.LastError)
		assert.NotNil(t, s.FailingSince)
	}
	assert.Empty(t, h.all())
}

// TestRunSecretNotInErrors: a TLS or HTTP failure leaves no signing secret,
// header value or url token in the error, last_error or the logs.
func TestRunSecretNotInErrors(t *testing.T) {
	e := newRunEnv(t)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("body tok-s3cr3t"))
	}))
	t.Cleanup(plain.Close)
	whsec := NewWebhookSecret()
	tlsSink := e.addSink(t, "webhook", "native", []string{"audit"},
		Config{URL: strings.Replace(plain.URL, "http://", "https://", 1) + "/?token=url-s3cr3t"}, &Secret{Current: whsec})
	otlpSink := e.addSink(t, "otlp", "ocsf", []string{"audit"}, Config{URL: plain.URL},
		&Secret{Headers: map[string]string{"Authorization": "Bearer tok-s3cr3t"}})
	e.event(t, "member.invite")

	for _, sink := range []uuid.UUID{tlsSink, otlpSink} {
		err := e.runUntil(t, sink, func(err error) bool { return err != nil })
		s := e.state(t, sink)
		require.NotNil(t, s.LastError)
		for _, text := range []string{err.Error(), *s.LastError, e.logs.String()} {
			if strings.Contains(text, whsec) || strings.Contains(text, "s3cr3t") {
				t.Fatal("a secret reached an error or the logs")
			}
		}
	}
}

// TestWebhookIDTracksBody: the same events in another format get another
// webhook-id, so a receiver that deduplicated the first body still takes
// the second (Ruling G7).
func TestWebhookIDTracksBody(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	h.status.Store(http.StatusInternalServerError)
	sink := e.webhookSink(t, h, "native")
	e.events(t, acts("member.invite", "member.remove")...)
	require.Error(t, e.runUntil(t, sink, func(err error) bool { return err != nil }))
	_, _, first := h.take()

	_, err := e.pool.Exec(t.Context(), "UPDATE audit_sink SET format = 'ocsf' WHERE id = $1", sink)
	require.NoError(t, err)
	h.status.Store(http.StatusOK)
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	_, _, second := h.take()
	require.Len(t, second, 1)
	prefix := func(id string) string { return id[:strings.LastIndex(id, "_")] }
	assert.Equal(t, prefix(first[0]), prefix(second[0]), "the same first and last event")
	assert.NotEqual(t, first[0], second[0], "another body, another id")
}
