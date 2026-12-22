package oidclogin

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oidclogin/dbq"
	"github.com/werbot/werbot/internal/identity/oidclogin/oidctest"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// The recheck reads refresh tokens of both kinds and stores the new one with
// the key of the organization.
func TestIdPLinkSealedWithOrgKey(t *testing.T) {
	s := newStand(t)
	b := s.second()
	s.linked(2 * time.Hour)
	b.signsIn("sub-carol", "carol@example.net")
	rowsB := b.rows("user_idp_link")
	s.requireOrgKey(b, "user_idp_link", "refresh_ciphertext")

	require.NoError(t, Recheck(t.Context(), s.store, s.svc, s.cfg))
	first, _ := s.linkState()
	s.linkToInstallationKey()
	require.NoError(t, Recheck(t.Context(), s.store, s.svc, s.cfg))
	rotated, _ := s.linkState()
	assert.NotEqual(t, first, rotated, "the IdP took the old token")
	s.requireOrgKey(b, "user_idp_link", "refresh_ciphertext")
	assert.Equal(t, rowsB, b.rows("user_idp_link"))
}

// tokens is the stored refresh tokens of the stand's organization.
func (s *stand) tokens() (out string) {
	s.t.Helper()
	require.NoError(s.t, s.pool.QueryRow(context.Background(), `SELECT string_agg(key_id || encode(refresh_ciphertext, 'hex'), ' ' ORDER BY subject)
		FROM user_idp_link WHERE org_id = $1`, s.org).Scan(&out))
	return out
}

// Links whose tokens cannot be opened keep them, and nobody is signed out: the
// key is lost, not the account. They are reported with their organization and
// number, and do not stop the checks of the other organizations.
func TestRecheckOrgWithoutKey(t *testing.T) {
	s := newStand(t)
	b := s.second()
	bob := s.linked(3 * time.Hour)
	b.signsIn("sub-carol", "carol@example.net")
	s.exec("UPDATE user_idp_link SET last_checked_at = now() - interval '2 hours' WHERE org_id = $1", b.org)
	s.staleLinks(s.idp.ID, 2, 3*time.Hour)
	s.op.Disable("sub-bob")
	s.op.Disable("sub-carol")
	refresh, _ := s.linkState()
	before := s.tokens()
	s.breakKey()
	logs := logTo(t)
	warning := "3 refresh tokens of organization " + s.org.String()

	err := Recheck(t.Context(), s.store, s.svc, s.cfg)
	require.ErrorIs(t, err, secretbox.ErrUnknownKey)
	require.ErrorContains(t, err, warning)
	cookies, cli := s.sessions(bob)
	assert.Equal(t, 1, cookies, "nobody asked the IdP about bob")
	assert.Empty(t, cli)
	assert.Equal(t, before, s.tokens())
	assert.Empty(t, b.rows("user_session"), "carol, refused by the IdP, is signed out")
	assert.Equal(t, 1, strings.Count(logs.String(), "level=WARN"), logs.String())
	assert.Contains(t, logs.String(), warning)
	for _, secret := range []string{refresh, "sub-bob", b.org.String()} {
		assert.NotContains(t, logs.String(), secret)
	}

	s.age(2 * time.Hour)
	assert.NoError(t, RecheckUser(t.Context(), s.store, s.svc, s.cfg, s.org, bob), "a store error stops no renewal")
	assert.Contains(t, logs.String(), "1 refresh tokens of organization "+s.org.String(), "the renewal met the broken key")
}

// An organization whose key the database does not give costs one wait, not one
// per link, and the links of the other organization are checked in the same run.
func TestRecheckWaitsOnceForKey(t *testing.T) {
	for name, tc := range map[string]struct {
		installation bool   // tokens of v1.2.0 and no key yet: sealing makes it
		lock         string // the key of the other organization is in memory
	}{
		"seal": {true, "SELECT 1 FROM organization WHERE id = 'ORG' FOR UPDATE"},
		"open": {false, "LOCK TABLE org_key IN ACCESS EXCLUSIVE MODE"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(t)
			b := s.second()
			bob := s.linked(3 * time.Hour)
			b.signsIn("sub-carol", "carol@example.net")
			s.exec("UPDATE user_idp_link SET last_checked_at = now() - interval '2 hours' WHERE org_id = $1", b.org)
			s.staleLinks(s.idp.ID, 2, 3*time.Hour) // three of the organization, all before carol's
			s.op.Disable("sub-carol")
			if tc.installation {
				ct, keyID, err := s.box.Seal([]byte("rt"))
				require.NoError(t, err)
				s.exec("UPDATE user_idp_link SET refresh_ciphertext = $1, key_id = $2 WHERE org_id = $3", ct, keyID, s.org)
				s.exec("DELETE FROM org_key WHERE org_id = $1", s.org)
			}
			s.keys.Forget(s.org)
			before := s.tokens()
			tx, err := s.pool.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			_, err = tx.Exec(t.Context(), strings.ReplaceAll(tc.lock, "ORG", s.org.String()))
			require.NoError(t, err)

			start := time.Now()
			err = Recheck(t.Context(), s.store, s.svc, s.cfg)
			took := time.Since(start)
			require.ErrorContains(t, err, "3 refresh tokens of organization "+s.org.String())
			assert.Greater(t, took, 2*time.Second, "the key was waited for")
			assert.Less(t, took, 5500*time.Millisecond, "one wait of 3 s")
			assert.Equal(t, before, s.tokens())
			cookies, _ := s.sessions(bob)
			assert.Equal(t, 1, cookies)
			assert.Empty(t, b.rows("user_session"), "carol, refused by the IdP, is signed out")
		})
	}
}

// A token that cannot be opened is the fault of its link: the next one of the
// organization is opened. An organization that lost its key gets no new one.
func TestOpenLinksOneBadToken(t *testing.T) {
	s := newStand(t)
	ct, keyID, err := s.store.SealRefresh(t.Context(), s.org, "rt")
	require.NoError(t, err)
	good := dbq.UserIdpLink{OrgID: s.org, Subject: "good", RefreshCiphertext: ct, KeyID: &keyID}
	bad := dbq.UserIdpLink{OrgID: s.org, Subject: "bad", RefreshCiphertext: ct, KeyID: new("org:00000000")}
	links, err := s.store.openLinks(t.Context(), []dbq.UserIdpLink{bad, good})
	require.ErrorIs(t, err, secretbox.ErrUnknownKey)
	assert.Equal(t, []Link{{OrgID: s.org, Subject: "good", Refresh: "rt"}}, links)

	s.exec("DELETE FROM org_key WHERE org_id = $1", s.org)
	s.keys.ForgetAll()
	links, err = s.store.openLinks(t.Context(), []dbq.UserIdpLink{good})
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	assert.Empty(t, links)
	assert.Empty(t, s.rows("org_key"))
}

// The IdP is not asked for a new token that could not be sealed: after the key
// is repaired the stored token still works and nobody was signed out.
func TestRecheckSealErrorKeepsToken(t *testing.T) {
	s := newStand(t)
	bob := s.linked(2 * time.Hour)
	s.secretToInstallationKey() // both open without the key of the organization
	s.linkToInstallationKey()
	refresh, _ := s.linkState()
	before, asked := s.tokens(), s.op.TokenRequests()
	s.breakKey()
	require.ErrorIs(t, Recheck(t.Context(), s.store, s.svc, s.cfg), secretbox.ErrUnknownKey)
	assert.Equal(t, before, s.tokens())
	assert.Equal(t, asked, s.op.TokenRequests(), "the IdP was not asked")

	s.repairKey()
	s.age(2 * time.Hour)
	require.NoError(t, Recheck(t.Context(), s.store, s.svc, s.cfg))
	cookies, cli := s.sessions(bob)
	assert.Equal(t, 1, cookies)
	assert.Empty(t, cli)
	assert.NotContains(t, s.rows("audit_event"), "idp.recheck.revoke")
	rotated, _ := s.linkState()
	assert.NotEqual(t, refresh, rotated, "the IdP took the kept token")
}

// A client secret that cannot be opened is a store error of the recheck, not an
// unreachable IdP: it is logged and returned, and signs nobody out.
func TestRecheckClientSecretError(t *testing.T) {
	s := newStand(t)
	b := s.second()
	bob := s.linked(2 * time.Hour)
	b.signsIn("sub-carol", "carol@example.net")
	s.age(2 * time.Hour)
	s.op.Disable("sub-bob")
	s.op.Disable("sub-carol")
	s.exec("UPDATE idp_oidc SET key_id = 'org:00000000' WHERE id = $1", s.idp.ID)
	before, logs := s.tokens(), logTo(t)

	require.ErrorIs(t, Recheck(t.Context(), s.store, s.svc, s.cfg), secretbox.ErrUnknownKey)
	assert.Contains(t, logs.String(), "org_id="+s.org.String()+" idp_id="+s.idp.ID.String())
	assert.Contains(t, logs.String(), "open client secret")
	assert.NotContains(t, logs.String(), "unreachable")
	assert.Equal(t, before, s.tokens())
	cookies, _ := s.sessions(bob)
	assert.Equal(t, 1, cookies)
	assert.Empty(t, b.rows("user_session"), "the other organization is checked")
}

// The renewal of a user with a link that cannot be opened still asks the other
// providers of the user.
func TestRecheckUserWithoutKeyOfOneLink(t *testing.T) {
	s := newStand(t)
	bob := s.linked(2 * time.Hour)
	other, err := s.store.Create(t.Context(), s.admin, IdP{Name: "other", Issuer: s.op.URL, ClientID: oidctest.ClientID,
		ClientSecret: oidctest.ClientSecret, Scopes: DefaultScopes, Enabled: true})
	require.NoError(t, err)
	s.exec(`INSERT INTO user_idp_link (user_id, idp_id, org_id, subject, refresh_ciphertext, key_id, last_checked_at)
		VALUES ($1, $2, $3, 'sub-other', '\x01', 'org:00000000', now() - interval '3 hours')`, bob, other.ID, s.org)
	s.op.Disable("sub-bob")
	assert.ErrorIs(t, RecheckUser(t.Context(), s.store, s.svc, s.cfg, s.org, bob), ErrIdPRejected)
	cookies, _ := s.sessions(bob)
	assert.Zero(t, cookies)
}
