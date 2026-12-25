package oauth_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// callbackOf is the callback URL of request id as whoever began the login can
// write it: without a proof.
func callbackOf(id uuid.UUID) string {
	return testWebURL + "/oauth/authorize/callback?id=" + id.String()
}

// row is the stored request id as one text, its code and its end included.
func (s loginStand) row(t *testing.T, id uuid.UUID) (row string) {
	t.Helper()
	require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT r::text FROM oauth_auth_request r WHERE id = $1", id).Scan(&row))
	return row
}

// callbackRefused asserts that the callback u gets a 400 without a redirect
// and leaves request id as it was.
func (s loginStand) callbackRefused(t *testing.T, name string, id uuid.UUID, u string) {
	t.Helper()
	before := s.row(t, id)
	code, loc := s.follow(t, u)
	assert.Equal(t, http.StatusBadRequest, code, name)
	assert.Empty(t, loc.String(), name)
	assert.True(t, s.row(t, id) == before, "%s: the request changed", name)
}

// captureLogs collects the log of the test from level debug on.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

// TestAppCallbackNeedsApproval: only the URL that the approval returned hands
// out the code. A second client that knows the id gets nothing, before, after
// and in place of the approving browser, and changes nothing for it.
func TestAppCallbackNeedsApproval(t *testing.T) {
	logs := captureLogs(t)
	s := newLoginStand(t)
	member := cookieAs(s.fx, s.fx.MemberID)
	id, other, refused, late := s.start(t, nil), s.start(t, nil), s.start(t, nil), s.start(t, nil)
	s.callbackRefused(t, "pending", id, callbackOf(id))

	redirect, err := s.approve(t, member, id)
	require.NoError(t, err)
	otherRedirect, err := s.approve(t, member, other)
	require.NoError(t, err)
	_, err = s.approve(t, cookieAs(s.fx, s.fx.OtherMemberID), refused)
	require.NoError(t, err)
	lateRedirect, err := s.approve(t, member, late)
	require.NoError(t, err)
	exec(t, s.stand, "UPDATE oauth_auth_request SET expires_at = now() WHERE id = $1", late)

	_, proof, ok := strings.Cut(redirect, "&proof=")
	require.True(t, ok && proof != "", "a proof")
	_, otherProof, _ := strings.Cut(otherRedirect, "&proof=")
	for name, u := range map[string]string{
		"id alone": callbackOf(id), "empty proof": callbackOf(id) + "&proof=", "proof of another request": callbackOf(id) + "&proof=" + otherProof,
		"part of the proof": redirect[:len(redirect)-1], "proof under another name": callbackOf(id) + "&PROOF=" + proof,
	} {
		s.callbackRefused(t, name, id, u)
	}
	s.callbackRefused(t, "refused login", refused, callbackOf(refused))
	s.callbackRefused(t, "refused login, proof of another", refused, callbackOf(refused)+"&proof="+proof)
	s.callbackRefused(t, "expired login", late, callbackOf(late))

	code, loc := s.follow(t, redirect)
	assert.Equal(t, http.StatusFound, code)
	assert.True(t, loc.Query().Get("code") != "", "the approving browser gets the code")
	s.callbackRefused(t, "after the code", id, callbackOf(id))
	code, loc = s.follow(t, lateRedirect)
	assert.Equal(t, http.StatusFound, code)
	assert.Equal(t, "interaction_required", loc.Query().Get("error"), "the approving browser learns of the end")

	slog.Info("log control")
	require.Contains(t, logs.String(), "log control")
	assert.False(t, strings.Contains(logs.String(), proof), "the proof is in the log")
}

// TestAppApproveDisabledMember: a member who is disabled is refused at the
// membership; access is not asked.
func TestAppApproveDisabledMember(t *testing.T) {
	s := newLoginStandWith(t, func(pool *pgxpool.Pool) oauth.Users {
		return identity.New(pool, &dbtest.Mails{}, identity.Config{WebURL: testWebURL, Box: testBox(t)})
	})
	member := cookieAs(s.fx, s.fx.MemberID)
	_, err := s.approve(t, member, s.start(t, nil))
	require.NoError(t, err)
	s.apps.calls = nil
	exec(t, s.stand, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", s.fx.MemberID)
	s.denied(t, member)
	assert.Empty(t, s.apps.calls)
}

// TestAppRefusalLog: a refused client and a request that was cancelled are
// logged at info, a database that cannot answer at error.
func TestAppRefusalLog(t *testing.T) {
	logs := captureLogs(t)
	s := newLoginStand(t)
	_, challenge := pkce()
	const refusal = ` msg="oauth: application client refused"`
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	s.p.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(gone, http.MethodGet, s.appURL(challenge, nil), nil))
	assert.Contains(t, logs.String(), "level=INFO"+refusal)
	assert.Contains(t, logs.String(), context.Canceled.Error())
	for _, c := range []struct {
		as            *pgxpool.Pool
		level, change string
	}{
		{s.pool, "INFO", "DELETE FROM oidc_app_client"},
		{dbtest.OwnerPool(t, s.app), "ERROR", "ALTER TABLE oidc_app_client RENAME TO moved"},
	} {
		_, err := c.as.Exec(t.Context(), c.change)
		require.NoError(t, err)
		logs.Reset()
		s.refused(t, c.level, s.appURL(challenge, url.Values{}))
		assert.Contains(t, logs.String(), "level="+c.level+refusal)
	}
}
