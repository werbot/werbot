package audit_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

func (e sinkEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	tag, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

// toInstallationKey seals the stored secret of sink id of org a with the
// installation key, as a server before the organization keys left it.
func (e sinkEnv) toInstallationKey(t *testing.T, id uuid.UUID) {
	t.Helper()
	ct, keyID, err := e.box.Seal(e.plain(t, id))
	require.NoError(t, err)
	e.exec(t, "UPDATE audit_sink SET secret_ciphertext = $1, key_id = $2 WHERE id = $3", ct, keyID, id)
}

// signedBy asserts that d carries the signatures of secrets, in this order.
func signedBy(t *testing.T, d delivery, secrets ...string) {
	t.Helper()
	ts, err := strconv.ParseInt(d.header.Get("webhook-timestamp"), 10, 64)
	require.NoError(t, err)
	sigs := strings.Fields(d.header.Get("webhook-signature"))
	require.Len(t, sigs, len(secrets))
	for i, s := range secrets {
		assert.Equal(t, signature(t, s, d.header.Get("webhook-id"), ts, d.body), sigs[i])
	}
}

// TestSinkSecretSealedWithOrgKey: the secret of a sink is sealed with the key of
// its organization. Test and the export sign the same with a secret of either
// key, and a new secret moves a sink of the installation key to the one of the
// organization and keeps the previous signature.
func TestSinkSecretSealedWithOrgKey(t *testing.T) {
	e := newSinkEnv(t)
	ofB, _, err := e.sinks.Create(t.Context(), e.b.Principal(e.b.AdminID), webhook("siem", "https://b.example.test"), "")
	require.NoError(t, err)
	rowB := e.row(t, ofB.ID)
	r := newReceiver(t)
	s, secret := e.create(t, webhook("siem", r.srv.URL), "")
	assert.Regexp(t, "^org:[0-9a-f]{8}$", *e.row(t, s.ID).KeyID)
	assert.NotEqual(t, *rowB.KeyID, *e.row(t, s.ID).KeyID)

	for _, kind := range []string{"organization", "installation"} {
		if kind == "installation" {
			e.toInstallationKey(t, s.ID)
			require.Equal(t, e.box.KeyID(), *e.row(t, s.ID).KeyID)
		}
		failure, err := e.sinks.Test(t.Context(), e.admin(), s.ID)
		require.NoError(t, err)
		require.Empty(t, failure, kind)
		signedBy(t, r.deliveries()[len(r.deliveries())-1], secret)
		e.runUntil(t, s.ID, r, e.event(t, "member.invite"))
		signedBy(t, r.deliveries()[len(r.deliveries())-1], secret)
	}

	kept := e.row(t, s.ID)
	_, err = e.sinks.Update(t.Context(), e.admin(), s, "")
	require.NoError(t, err)
	assert.Equal(t, kept.Ciphertext, e.row(t, s.ID).Ciphertext, "an empty secret keeps the stored one as sealed")
	fresh := export.NewWebhookSecret()
	_, err = e.sinks.Update(t.Context(), e.admin(), s, fresh)
	require.NoError(t, err)
	assert.Equal(t, secret, e.secret(t, s.ID).Previous) // e.secret asserts the kind of key
	e.runUntil(t, s.ID, r, e.event(t, "member.remove"))
	signedBy(t, r.deliveries()[len(r.deliveries())-1], fresh, secret)
	assert.Equal(t, rowB, e.row(t, ofB.ID))
}

// TestModuleSinkSecretOfEitherKey: an update of a module sink without a secret
// validates with the stored one, whichever key it has.
func TestModuleSinkSecretOfEitherKey(t *testing.T) {
	e := newKindEnv(t)
	s, _, err := e.sinks.Create(t.Context(), e.admin(), moduleSink("siem", `{"n": 1}`), "tok-raw")
	require.NoError(t, err)
	for _, convert := range []func(){func() {}, func() { e.toInstallationKey(t, s.ID) }} {
		convert()
		s.Name += "x"
		_, err = e.sinks.Update(t.Context(), e.admin(), s, "")
		require.NoError(t, err)
		e.fake.mu.Lock()
		assert.Equal(t, "tok-raw", string(e.fake.validated[len(e.fake.validated)-1].secret))
		e.fake.mu.Unlock()
	}
}

// TestSinkKeyErrorStoresNothing: with a data key this server cannot unwrap no
// sink is made and no stored secret changes, not even one the installation key
// opens. The admin of a core and a module sink is sent to the operator, not asked
// for the secret again, and the log has the cause. Test names the reason. The admin can still delete the sink, and another
// organization goes on.
func TestSinkKeyErrorStoresNothing(t *testing.T) {
	e := newKindEnv(t)
	b := e.b.Principal(e.b.AdminID)
	r := newReceiver(t)
	s, secret := e.create(t, webhook("siem", r.srv.URL), "")
	old, _ := e.create(t, webhook("old", r.srv.URL), "")
	e.toInstallationKey(t, old.ID)
	mod, _ := e.create(t, moduleSink("mod", `{"n": 1}`), "tok-raw")
	failure, err := e.sinks.Test(t.Context(), e.admin(), s.ID)
	require.NoError(t, err)
	require.Empty(t, failure, "positive control")
	e.exec(t, "UPDATE org_key SET wrap_key_id = '00000000' WHERE org_id = $1", e.a.OrgID)
	e.keys.ForgetAll()
	sent, before := len(r.deliveries()), []sinkRow{e.row(t, s.ID), e.row(t, old.ID), e.row(t, mod.ID)}

	refused := func(err error) {
		t.Helper()
		require.EqualError(t, apperr.ToConnect(err),
			"failed_precondition: the encryption key of the organization cannot be read; ask the operator: failed precondition")
	}
	prev := slog.Default()
	slog.SetDefault(e.deps.Logger)
	t.Cleanup(func() { slog.SetDefault(prev) })
	_, _, err = e.sinks.Create(t.Context(), e.admin(), webhook("new", r.srv.URL), "")
	refused(err)
	assert.Contains(t, e.logs.String(), "org_id="+e.a.OrgID.String()+" sink=new err=")
	assert.Contains(t, e.logs.String(), secretbox.ErrUnknownKey.Error())
	list, err := e.sinks.List(t.Context(), e.admin())
	require.NoError(t, err)
	assert.Len(t, list, 3, "nothing was stored")
	_, err = e.sinks.Update(t.Context(), e.admin(), old, export.NewWebhookSecret())
	refused(err)
	for _, sink := range []audit.Sink{s, mod} {
		for _, raw := range []string{"", export.NewWebhookSecret()} {
			_, err = e.sinks.Update(t.Context(), e.admin(), sink, raw)
			refused(err)
		}
	}
	reason := "sink secret cannot be opened: it was encrypted with a key this server does not have"
	assert.Equal(t, before, []sinkRow{e.row(t, s.ID), e.row(t, old.ID), e.row(t, mod.ID)})
	failure, err = e.sinks.Test(t.Context(), e.admin(), s.ID)
	require.NoError(t, err)
	assert.Equal(t, reason, failure)
	assert.Len(t, r.deliveries(), sent, "nothing goes out unsigned")
	shown, err := json.Marshal(list)
	require.NoError(t, err)
	assert.NotContains(t, string(shown), secret)

	ofB, _, err := e.sinks.Create(t.Context(), b, webhook("new", r.srv.URL), "")
	require.NoError(t, err)
	failure, err = e.sinks.Test(t.Context(), b, ofB.ID)
	require.NoError(t, err)
	assert.Empty(t, failure)
	require.NoError(t, e.sinks.Delete(t.Context(), e.admin(), s.ID))
}

// TestSinkKeyNotReadInTime: while the data key is not read in time, an update of
// a sink that needs it and a new sink are Unavailable, for a core and a module
// kind, with and without a new secret; nothing is stored, and each leaves one log
// line. A caller that left leaves none. The sinks can be disabled. Test names the
// reason. Another organization, whose key is cached, goes on, and the same
// updates work when the key can be read again.
func TestSinkKeyNotReadInTime(t *testing.T) {
	e := newKindEnv(t)
	b := e.b.Principal(e.b.AdminID)
	core, _ := e.create(t, webhook("core", "https://a.example.test"), "")
	mod, _ := e.create(t, moduleSink("mod", `{"n": 1}`), "tok-raw")
	core2, _ := e.create(t, webhook("core2", "https://a.example.test"), "")
	mod2, _ := e.create(t, moduleSink("mod2", `{"n": 1}`), "tok-raw")
	sinks := []audit.Sink{core, mod, core2, mod2}
	ofB, _, err := e.sinks.Create(t.Context(), b, webhook("core", "https://b.example.test"), "")
	require.NoError(t, err)
	rows := func() (out []sinkRow) {
		for _, s := range sinks {
			_, err := e.sinks.Update(t.Context(), e.admin(), s, "")
			require.NoError(t, err)
			out = append(out, e.row(t, s.ID))
		}
		return out
	}
	before := rows() // positive control

	e.keys.Forget(e.a.OrgID)
	release := e.takeKeyConns(t)
	prev := slog.Default()
	slog.SetDefault(e.deps.Logger)
	t.Cleanup(func() { slog.SetDefault(prev) })
	update := func(s audit.Sink, raw string) func(context.Context) error {
		return func(ctx context.Context) error { _, err := e.sinks.Update(ctx, e.admin(), s, raw); return err }
	}
	calls := map[string]func(context.Context) error{ // by the sink in the log
		core.ID.String():  update(core, ""),
		mod.ID.String():   update(mod, ""),
		core2.ID.String(): update(core2, export.NewWebhookSecret()),
		mod2.ID.String():  update(mod2, "tok-new"),
		"third": func(ctx context.Context) error {
			_, _, err := e.sinks.Create(ctx, e.admin(), webhook("third", "https://c.example.test"), "")
			return err
		},
	}
	// all runs every call at once and passes each error to check.
	all := func(ctx context.Context, check func(sink string, err error)) {
		var wg sync.WaitGroup
		for sink, call := range calls {
			wg.Go(func() { check(sink, call(ctx)) })
		}
		wg.Wait()
	}
	left, leave := context.WithCancel(t.Context())
	time.AfterFunc(300*time.Millisecond, leave)
	all(left, func(sink string, err error) { assert.Error(t, err, sink) })
	assert.Empty(t, e.logs.String())
	all(t.Context(), func(sink string, err error) {
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(err)), sink)
		assert.ErrorContains(t, err, "the data key of the organization could not be read", sink)
	})
	assert.Equal(t, len(calls), strings.Count(e.logs.String(), "\n"), e.logs.String())
	for sink := range calls {
		assert.Contains(t, e.logs.String(), "org_id="+e.a.OrgID.String()+" sink="+sink+" err=")
	}
	failure, err := e.sinks.Test(t.Context(), e.admin(), core.ID)
	require.NoError(t, err)
	assert.Equal(t, "sink secret cannot be opened: the data key of the organization could not be read", failure)

	e.logs.Reset()
	for _, s := range sinks {
		s.Enabled = false
		got, err := e.sinks.Update(t.Context(), e.admin(), s, "")
		require.NoError(t, err)
		assert.False(t, got.Enabled)
	}
	assert.Empty(t, e.logs.String(), "disabling does not open the secret")
	_, err = e.sinks.Update(t.Context(), b, ofB, "")
	require.NoError(t, err)

	release()
	assert.Equal(t, before, rows())
	list, err := e.sinks.List(t.Context(), e.admin())
	require.NoError(t, err)
	assert.Len(t, list, len(sinks))
}

// takeKeyConns takes every connection the keys have; release gives them back.
func (e sinkEnv) takeKeyConns(t *testing.T) (release func()) {
	t.Helper()
	conns := e.keys.Pool().AcquireAllIdle(t.Context())
	for len(conns) < int(e.keys.Pool().Config().MaxConns) {
		c, err := e.keys.Pool().Acquire(t.Context())
		require.NoError(t, err)
		conns = append(conns, c)
	}
	release = func() {
		for _, c := range conns {
			c.Release()
		}
	}
	t.Cleanup(release) // a second time does nothing
	return release
}
