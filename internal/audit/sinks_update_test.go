package audit_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// TestUpdateSinkRotatesSecret: a new whsec_ keeps the previous one for 24 h
// and the next delivery carries both signatures; an empty secret keeps the
// stored one.
func TestUpdateSinkRotatesSecret(t *testing.T) {
	e := newSinkEnv(t)
	r := newReceiver(t)
	s, old := e.create(t, webhook("rot", r.srv.URL), "")
	fresh := export.NewWebhookSecret()

	s.Categories = []string{"audit", "sessions"}
	got, err := e.sinks.Update(t.Context(), e.admin(), s, fresh)
	require.NoError(t, err)
	assert.Equal(t, []string{"audit", "sessions"}, got.Categories)
	sec := e.secret(t, s.ID)
	assert.Equal(t, fresh, sec.Current)
	assert.Equal(t, old, sec.Previous)
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), sec.PreviousUntil, time.Minute)

	failure, err := e.sinks.Test(t.Context(), e.admin(), s.ID)
	require.NoError(t, err)
	require.Empty(t, failure)
	d := r.deliveries()[0]
	ts, err := strconv.ParseInt(d.header.Get("webhook-timestamp"), 10, 64)
	require.NoError(t, err)
	sigs := strings.Fields(d.header.Get("webhook-signature"))
	require.Len(t, sigs, 2, "current and previous signatures")
	for i, secret := range []string{fresh, old} {
		assert.Equal(t, signature(t, secret, d.header.Get("webhook-id"), ts, d.body), sigs[i])
	}

	_, err = e.sinks.Update(t.Context(), e.admin(), s, "")
	require.NoError(t, err)
	assert.Equal(t, sec, e.secret(t, s.ID), "an empty secret keeps the stored one")
	updates := e.audits(t, "audit_sink.update")
	require.Len(t, updates, 2)
	assert.Equal(t, map[string]any{"name": "rot", "format": "native", "categories": []any{"audit", "sessions"},
		"enabled": true, "secret_rotated": true}, updates[0])
	assert.Equal(t, false, updates[1]["secret_rotated"])

	s.Kind = "otlp"
	_, err = e.sinks.Update(t.Context(), e.admin(), s, "")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "the kind never changes")
	s.Kind = "webhook"
	_, err = e.sinks.Update(t.Context(), e.b.Principal(e.b.AdminID), s, "")
	require.ErrorIs(t, err, apperr.ErrNotFound)
}

// signature is the Standard Webhooks signature of body by secret.
func signature(t *testing.T, secret, id string, ts int64, body []byte) string {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	require.NoError(t, err)
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s.%d.", id, ts)
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// TestUpdateSinkURLNeedsSecret (Ruling G4): a new url of an OTLP sink with
// headers needs the headers again; webhook and syslog keep their secret.
func TestUpdateSinkURLNeedsSecret(t *testing.T) {
	e := newSinkEnv(t)
	hdr := `{"authorization": "Bearer h-s3cret"}`
	s, _ := e.create(t, audit.Sink{Name: "otel", Kind: "otlp", Format: "ocsf", Categories: []string{"audit"},
		Config: export.Config{URL: "http://127.0.0.1:4318"}, Enabled: true}, hdr)

	s.Config.URL = "https://collector.example.com"
	_, err := e.sinks.Update(t.Context(), e.admin(), s, "")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.Contains(t, err.Error(), "changing the url needs the headers again")
	off := s
	off.Enabled = false
	_, err = e.sinks.Update(t.Context(), e.admin(), off, "")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "also while it is disabled")
	off.Config.URL, off.Format = "http://127.0.0.1:4318", "leef"
	_, err = e.sinks.Update(t.Context(), e.admin(), off, "")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "a format of another kind")
	got, err := e.sinks.Update(t.Context(), e.admin(), s, `{"authorization": "Bearer other"}`)
	require.NoError(t, err)
	assert.Equal(t, "https://collector.example.com", got.Config.URL)
	assert.Equal(t, map[string]string{"authorization": "Bearer other"}, e.secret(t, s.ID).Headers)

	bare, _ := e.create(t, audit.Sink{Name: "bare", Kind: "otlp", Format: "ocsf", Categories: []string{"audit"},
		Config: export.Config{URL: "http://127.0.0.1:4318"}, Enabled: true}, "")
	bare.Config.URL = "http://127.0.0.1:4319"
	_, err = e.sinks.Update(t.Context(), e.admin(), bare, "")
	require.NoError(t, err, "no stored headers: nothing to resend")

	w, secret := e.create(t, webhook("hook", "https://a.example.com"), "")
	w.Config.URL = "https://b.example.com"
	_, err = e.sinks.Update(t.Context(), e.admin(), w, "")
	require.NoError(t, err, "a webhook key is never sent")
	assert.Equal(t, secret, e.secret(t, w.ID).Current)
}

// TestUpdateSinkReenableClearsFailing: re-enabling a sink starts a new
// failing episode, so the old one never alerts at once.
func TestUpdateSinkReenableClearsFailing(t *testing.T) {
	e := newSinkEnv(t)
	s, _ := e.create(t, webhook("flaky", "https://h.example.com"), "")
	_, err := e.sys.Exec(t.Context(), `UPDATE audit_sink SET failing_since = now() - interval '2 hours',
		alerted_at = now(), last_error = 'webhook: status 500' WHERE id = $1`, s.ID)
	require.NoError(t, err)

	s.Enabled = false
	got, err := e.sinks.Update(t.Context(), e.admin(), s, "")
	require.NoError(t, err)
	require.NotNil(t, got.FailingSince, "disabling keeps the episode")
	s.Enabled = true
	got, err = e.sinks.Update(t.Context(), e.admin(), s, "")
	require.NoError(t, err)
	assert.Nil(t, got.FailingSince)
	assert.Equal(t, "webhook: status 500", got.LastError, "the last error stays visible")
	var alerted *time.Time
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT alerted_at FROM audit_sink WHERE id = $1", s.ID).Scan(&alerted))
	assert.Nil(t, alerted)
}

// TestTestSink: Test delivers one audit.test event and reports the result;
// the cursor, the chain and the journal do not change.
func TestTestSink(t *testing.T) {
	e := newSinkEnv(t)
	r := newReceiver(t)
	s, _ := e.create(t, webhook("probe", r.srv.URL), "")
	o, _ := e.create(t, audit.Sink{Name: "chain", Kind: "webhook", Format: "ocsf", Categories: []string{"audit"},
		Config: export.Config{URL: r.srv.URL}, Enabled: true}, "")
	before, beforeO := e.row(t, s.ID), e.row(t, o.ID)
	var events int
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event").Scan(&events))

	failure, err := e.sinks.Test(t.Context(), e.admin(), s.ID)
	require.NoError(t, err)
	assert.Empty(t, failure)
	require.Len(t, r.deliveries(), 1)
	assert.Equal(t, "audit.test", r.deliveries()[0].events[0].Action)

	r.status.Store(http.StatusInternalServerError)
	failure, err = e.sinks.Test(t.Context(), e.admin(), s.ID)
	require.NoError(t, err, "a failed delivery is a result, not an RPC error")
	assert.Equal(t, "webhook: status 500", failure)

	r.status.Store(http.StatusOK)
	failure, err = e.sinks.Test(t.Context(), e.admin(), o.ID)
	require.NoError(t, err)
	assert.Empty(t, failure)

	assert.Equal(t, before, e.row(t, s.ID))
	assert.Equal(t, beforeO, e.row(t, o.ID), "the OCSF chain is a temporary copy")
	var after int
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event").Scan(&after))
	assert.Equal(t, events, after, "Test writes no audit")
	_, err = e.sinks.Test(t.Context(), e.b.Principal(e.b.AdminID), s.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound)
}

// TestUpdateSinkValidation: Update checks the new config by the Create rules
// (export.Open does not refuse userinfo); a refused update stores nothing.
func TestUpdateSinkValidation(t *testing.T) {
	e := newSinkEnv(t)
	s, _ := e.create(t, webhook("hook", "https://h.example.com"), "")
	stored := e.row(t, s.ID)
	for name, c := range map[string]struct {
		mutate func(*audit.Sink)
		text   string
	}{
		"userinfo":   {func(s *audit.Sink) { s.Config.URL = "https://user:pw@h.example.com" }, "credentials in url are not allowed; use the secret"},
		"plain text": {func(s *audit.Sink) { s.Config.URL = "http://10.0.0.1/hook" }, "plain-text sinks are allowed only on a loopback host"},
		"cef":        {func(s *audit.Sink) { s.Format = "cef" }, "cef format requires syslog"},
	} {
		in := s
		c.mutate(&in)
		_, err := e.sinks.Update(t.Context(), e.admin(), in, "")
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		assert.Contains(t, err.Error(), c.text, name)
	}
	list, err := e.sinks.List(t.Context(), e.admin())
	require.NoError(t, err)
	assert.Equal(t, s, list[0], "the stored sink is unchanged")
	assert.Equal(t, stored, e.row(t, s.ID))
	assert.Empty(t, e.audits(t, "audit_sink.update"))
}

// TestForeignSinkTakesNoLock: Update and Reset of another organization's
// sink are NotFound before they touch its lock, so they neither wait for
// its export nor keep its export from running.
func TestForeignSinkTakesNoLock(t *testing.T) {
	e := newSinkEnv(t)
	s, _ := e.create(t, webhook("hook", "https://h.example.com"), "")
	tx, err := e.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), "SELECT pg_advisory_xact_lock(1464156738, hashtext($1::text))", s.ID.String())
	require.NoError(t, err)

	other := e.b.Principal(e.b.AdminID)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = e.sinks.Update(ctx, other, s, "")
	require.ErrorIs(t, err, apperr.ErrNotFound, "update must not wait for the lock")
	_, err = e.sinks.Reset(ctx, other, s.ID, time.Now())
	require.ErrorIs(t, err, apperr.ErrNotFound, "reset must not wait for the lock")
}

// TestStoredSecretUnreadable: a stored secret that cannot be opened fails
// Update (precondition) and Test with the fixed text, never the input.
func TestStoredSecretUnreadable(t *testing.T) {
	e := newSinkEnv(t)
	s, _ := e.create(t, webhook("hook", "https://h.example.com"), "")
	_, err := e.sys.Exec(t.Context(), "UPDATE audit_sink SET secret_ciphertext = '\\x00' WHERE id = $1", s.ID)
	require.NoError(t, err)

	_, err = e.sinks.Update(t.Context(), e.admin(), s, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	require.ErrorIs(t, err, export.ErrSecret)
	failure, err := e.sinks.Test(t.Context(), e.admin(), s.ID)
	require.NoError(t, err)
	assert.Equal(t, "sink secret cannot be opened", failure)
}

// TestSinkTestTimeout: Test against a receiver that accepts and never
// answers gives up after DeliveryTimeout with the context error.
func TestSinkTestTimeout(t *testing.T) {
	e := newSinkEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }() // never answers
		}
	}()
	s, _ := e.create(t, webhook("silent", "http://"+ln.Addr().String()), "")

	ctx, cancel := context.WithTimeout(t.Context(), export.DeliveryTimeout+5*time.Second) // ends a call without the bound
	defer cancel()
	start := time.Now()
	failure, err := e.sinks.Test(ctx, e.admin(), s.ID)
	d := time.Since(start)
	require.NoError(t, err)
	assert.Contains(t, failure, "context deadline exceeded")
	assert.GreaterOrEqual(t, d, export.DeliveryTimeout)
	assert.Less(t, d, export.DeliveryTimeout+2*time.Second, "Test is bounded by DeliveryTimeout")
}
