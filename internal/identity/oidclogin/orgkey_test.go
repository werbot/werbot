package oidclogin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oidclogin/oidctest"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// second is a stand of another organization on the same server and OP, with an
// IdP that signs new users up.
func (s *stand) second() *stand {
	s.t.Helper()
	o := *s
	o.org = dbtest.Org(s.t, s.pool)
	o.admin = principal.Principal{OrgID: o.org, UserID: dbtest.User(s.t, s.pool, o.org, principal.RoleAdmin), Role: principal.RoleAdmin}
	var err error
	o.idp, err = s.store.Create(context.Background(), o.admin, IdP{Name: "corp", Issuer: s.op.URL, ClientID: oidctest.ClientID,
		ClientSecret: oidctest.ClientSecret, Scopes: DefaultScopes, AllowSignup: true, Enabled: true})
	require.NoError(s.t, err)
	return &o
}

// secretToInstallationKey stores the client secret of the stand's IdP as v1.2.0 did.
func (s *stand) secretToInstallationKey() {
	s.t.Helper()
	ct, keyID, err := s.box.Seal([]byte(oidctest.ClientSecret))
	require.NoError(s.t, err)
	s.exec("UPDATE idp_oidc SET client_secret_ciphertext = $1, key_id = $2 WHERE org_id = $3", ct, keyID, s.org)
}

// linkToInstallationKey stores the refresh token of bob's link as v1.2.0 did,
// last checked 2 hours ago.
func (s *stand) linkToInstallationKey() {
	s.t.Helper()
	refresh, _ := s.linkState()
	ct, keyID, err := s.box.Seal([]byte(refresh))
	require.NoError(s.t, err)
	s.exec("UPDATE user_idp_link SET refresh_ciphertext = $1, key_id = $2, last_checked_at = now() - interval '2 hours' WHERE subject = 'sub-bob'",
		ct, keyID)
}

// repairKey undoes breakKey.
func (s *stand) repairKey() {
	s.t.Helper()
	s.exec("UPDATE org_key SET wrap_key_id = $1 WHERE org_id = $2", s.box.KeyID(), s.org)
	s.keys.ForgetAll()
}

// breakKey makes the stored key of the stand's organization unreadable.
func (s *stand) breakKey() {
	s.t.Helper()
	s.exec("UPDATE org_key SET wrap_key_id = 'deadbeef' WHERE org_id = $1", s.org)
	s.keys.ForgetAll()
}

// rows is what the stand's organization has in table, as text.
func (s *stand) rows(table string) string {
	s.t.Helper()
	var out string
	require.NoError(s.t, s.pool.QueryRow(context.Background(),
		"SELECT coalesce(string_agg(x::text, E'\\n' ORDER BY x::text), '') FROM "+table+" x WHERE org_id = $1", s.org).Scan(&out))
	return out
}

// requireOrgKey checks that the sealed value of the stand's organization has
// its key, which other does not have.
func (s *stand) requireOrgKey(other *stand, table, column string) {
	s.t.Helper()
	ctx := context.Background()
	var ct []byte
	var keyID string
	require.NoError(s.t, s.pool.QueryRow(ctx, "SELECT "+column+", key_id FROM "+table+" WHERE org_id = $1", s.org).Scan(&ct, &keyID))
	require.True(s.t, strings.HasPrefix(keyID, orgkey.KeyIDPrefix), keyID)
	_, err := s.keys.Open(ctx, s.org, ct, keyID)
	require.NoError(s.t, err)
	_, err = s.keys.Open(ctx, other.org, ct, keyID)
	require.ErrorIs(s.t, err, secretbox.ErrUnknownKey)
}

// signsIn signs subject in through the stand's IdP.
func (s *stand) signsIn(subject, email string) {
	s.t.Helper()
	s.op.SetUser(subject, map[string]any{"email": email, "email_verified": true})
	p, ok := s.session(s.login("/", nil))
	require.True(s.t, ok, "signed in")
	require.Equal(s.t, s.org, p.OrgID)
}

// logTo sends the default log to a buffer until the test ends.
func logTo(t *testing.T) *lockedBuffer {
	t.Helper()
	logs, prev := &lockedBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return logs
}

// The client secret is sealed with the key of the IdP's organization, and a
// login works with it and with one v1.2.0 sealed. The first login of a new
// user makes the key when the organization has none.
func TestIdPSecretSealedWithOrgKey(t *testing.T) {
	s := newStand(t)
	b := s.second()
	s.requireOrgKey(b, "idp_oidc", "client_secret_ciphertext")
	b.requireOrgKey(s, "idp_oidc", "client_secret_ciphertext")
	in := s.idp
	in.ClientSecret = oidctest.ClientSecret // sent anew: sealed again
	_, err := s.store.Update(t.Context(), s.admin, in)
	require.NoError(t, err)
	s.requireOrgKey(b, "idp_oidc", "client_secret_ciphertext")
	s.bob()
	s.signsIn("sub-bob", "bob@example.com")

	before := s.rows("idp_oidc") + s.rows("org_key")
	b.secretToInstallationKey()
	b.exec("DELETE FROM org_key WHERE org_id = $1", b.org)
	b.keys.ForgetAll()
	b.signsIn("sub-carol", "carol@example.net")
	b.requireOrgKey(s, "user_idp_link", "refresh_ciphertext")
	assert.Equal(t, before, s.rows("idp_oidc")+s.rows("org_key"), "the other organization is unchanged")
}

// An organization whose key cannot be read signs nobody in: the answers are
// those of an unknown provider and of any failed login.
func TestIdPKeyErrorRefusesLogin(t *testing.T) {
	s := newStand(t)
	b := s.second()
	s.bob()
	s.signsIn("sub-bob", "bob@example.com")
	sessions := s.rows("user_session")
	s.breakKey()
	logs := logTo(t)
	start := func(id uuid.UUID) (int, string) {
		res, err := s.browser().Get(s.srv.URL + "/api/oidc/" + id.String() + "/start")
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		return res.StatusCode, string(body)
	}
	status, body := start(s.idp.ID)
	unknown, unknownBody := start(uuid.New())
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, unknown, status)
	assert.Equal(t, unknownBody, body)
	b.signsIn("sub-carol", "carol@example.net")

	// The key breaks between the start and the callback.
	br := b.browser()
	cb := b.authorize(br, "/")
	b.breakKey()
	res := b.get(br, cb.String())
	assert.Equal(t, loginFailed, res.Location)
	_, ok := b.session(res)
	assert.False(t, ok)

	assert.Equal(t, sessions, s.rows("user_session"))
	assert.Equal(t, 2, strings.Count(logs.String(), "identity provider not readable"), "the unknown provider is not logged")
	for _, o := range []*stand{s, b} {
		assert.Regexp(t, "idp_id="+o.idp.ID.String()+` err="open client secret: .* org_id=`+o.org.String(), logs.String())
	}
	assert.NotContains(t, logs.String(), oidctest.ClientSecret)
}

// noRowStore cannot read the row of an IdP.
type noRowStore struct{ IdPStore }

func (noRowStore) Get(context.Context, uuid.UUID) (IdP, error) {
	return IdP{}, errors.New("database down")
}

// The warning of a sign-in names no organization when none is known, and a
// request the browser cancelled writes none.
func TestIdPNotReadableLog(t *testing.T) {
	s, logs := newStand(t), logTo(t)
	_, ok := (&handler{store: noRowStore{}}).lookup(t.Context(), s.idp.ID.String())
	assert.False(t, ok)
	assert.Contains(t, logs.String(), "idp_id="+s.idp.ID.String())
	assert.NotContains(t, logs.String(), "org_id")

	logs = logTo(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, ok = (&handler{store: s.store}).lookup(ctx, s.idp.ID.String())
	assert.False(t, ok)
	assert.Empty(t, logs.String())
	_, ok = (&handler{store: s.store}).lookup(t.Context(), s.idp.ID.String())
	assert.True(t, ok)
}

// A refresh token that cannot be sealed refuses the login: no session, link or
// new user, and no token in the log.
func TestLinkSealErrorRefusesLogin(t *testing.T) {
	s := newStand(t).second()
	s.secretToInstallationKey()
	s.signsIn("sub-carol", "carol@example.net")
	state := func() string {
		return s.rows("membership") + s.rows("user_session") + s.rows("user_idp_link") + s.rows("audit_event") + s.rows("org_key")
	}
	s.breakKey()
	before, logs := state(), logTo(t)
	var tokens struct {
		Refresh string `json:"refresh_token"`
	}
	op := s.cfg.HTTPClient.Transport
	s.cfg.HTTPClient.Transport = rtFunc(func(r *http.Request) (*http.Response, error) {
		res, err := op.RoundTrip(r)
		if err != nil || !strings.HasSuffix(r.URL.Path, "/token") {
			return res, err
		}
		body, err := io.ReadAll(res.Body)
		res.Body = io.NopCloser(bytes.NewReader(body))
		return res, errors.Join(err, json.Unmarshal(body, &tokens))
	})
	s.op.SetUser("sub-dave", map[string]any{"email": "dave@example.net", "email_verified": true})
	res := s.login("/", nil)
	assert.Equal(t, loginFailed, res.Location)
	_, ok := s.session(res)
	assert.False(t, ok)
	assert.Equal(t, before, state())
	assert.Contains(t, logs.String(), "step=seal")
	require.NotEmpty(t, tokens.Refresh)
	assert.NotContains(t, logs.String(), tokens.Refresh)
}

// A provider whose secret cannot be sealed is not stored; a change that keeps
// the secret needs no key.
func TestIdPSealErrorStoresNothing(t *testing.T) {
	s := newStand(t)
	s.breakKey()
	before := s.rows("idp_oidc") + s.rows("audit_event") + s.rows("org_key")
	in := s.idp
	in.Name, in.ClientSecret = "new", "s3cret-new"
	_, err := s.store.Create(t.Context(), s.admin, in)
	require.Error(t, err)
	assert.EqualError(t, apperr.ToConnect(err), "internal: internal error")
	_, err = s.store.Update(t.Context(), s.admin, in)
	require.Error(t, err)
	assert.EqualError(t, apperr.ToConnect(err), "internal: internal error")
	assert.Equal(t, before, s.rows("idp_oidc")+s.rows("audit_event")+s.rows("org_key"))

	in.ClientSecret = ""
	_, err = s.store.Update(t.Context(), s.admin, in)
	require.NoError(t, err)
}
