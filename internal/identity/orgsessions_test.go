package identity

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestRevokeOrgSessions: every browser and CLI session of the organization ends
// and the runs of the CLI sessions with them; those of the same person in another
// organization go on. A CLI session that was revoked before keeps its reason, and
// what fails in the end of the runs leaves every session.
func TestRevokeOrgSessions(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	bob := seedUser(t, s.pool, s.acme, "bob", principal.RoleOwner)
	inAcme := []string{s.token, sessionIn(t, s.svc, s.pool, bob, s.acme)}
	inOther := sessionIn(t, s.svc, s.pool, s.alice, s.other)
	before := s.cliLogin(t, s.acme, bob)
	_, err := s.pool.Exec(t.Context(), "UPDATE cli_session SET revoked_at = now(), revoke_reason = 'logout'")
	require.NoError(t, err)
	cli := []cliTokens{s.cliLogin(t, s.acme, s.alice), s.cliLogin(t, s.acme, bob)}
	cliOther := s.cliLogin(t, s.other, s.alice)
	revoke := func() error {
		return dbx.System(t.Context(), s.pool, dbx.ReasonInstance, func(tx pgx.Tx) error { return s.svc.RevokeOrgSessions(t.Context(), tx, s.acme) })
	}
	live := func(want bool) {
		t.Helper()
		for _, token := range inAcme {
			_, err := s.svc.AuthenticateSession(t.Context(), token)
			assert.Equal(t, want, err == nil, err)
			assert.True(t, err == nil || errors.Is(err, apperr.ErrUnauthenticated), err)
		}
		for _, tokens := range cli {
			_, ok := whoami(t, s.srv, bearerHeader(tokens.AccessToken))
			assert.Equal(t, want, ok)
		}
		_, err := s.svc.AuthenticateSession(t.Context(), inOther)
		assert.NoError(t, err, "the browser of alice in the other organization")
		_, ok := whoami(t, s.srv, bearerHeader(cliOther.AccessToken))
		assert.True(t, ok, "the CLI of alice in the other organization")
	}
	live(true)

	s.svc.SetDeprovisionDeps(DeprovisionDeps{EndSessionRuns: func(context.Context, pgx.Tx, []uuid.UUID, string) error { return errors.New("lost") }})
	require.Error(t, revoke())
	live(true)

	ends := recordRunEnds(s.svc)
	require.NoError(t, revoke())
	live(false)
	assert.Equal(t, []string{"org_state"}, ends.reasons)
	assert.ElementsMatch(t, revokedIDs(t, s.pool, "org_state"), ends.ids)
	assert.Len(t, ends.ids, 2)
	assert.ElementsMatch(t, []string{"logout", "org_state", "org_state", ""}, revokeReasons(t, s.pool))
	for _, tokens := range append(cli, before) {
		assert.Equal(t, "invalid_grant", s.refresh(t, tokens.RefreshToken).Error)
	}
}

// TestGetSessionOrganizationState: the session and the list of the organizations
// say in which state each is, and the session when a deleted one is purged.
func TestGetSessionOrganizationState(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	at := time.Date(2031, 2, 3, 4, 5, 6, 0, time.UTC)
	states := func() (string, map[string]string, *werbotv1.GetSessionResponse) {
		t.Helper()
		me, err := s.auth().GetSession(t.Context(), cookieReq(&werbotv1.GetSessionRequest{}, s.token))
		require.NoError(t, err)
		mine, err := s.auth().ListMyOrganizations(t.Context(), cookieReq(&werbotv1.ListMyOrganizationsRequest{}, s.token))
		require.NoError(t, err)
		all := map[string]string{}
		for _, o := range mine.Msg.GetOrganizations() {
			all[o.GetName()] = o.GetState()
		}
		return me.Msg.GetOrganizationState(), all, me.Msg
	}
	for _, tc := range []struct {
		state string
		purge *time.Time
	}{{"active", nil}, {"suspended", nil}, {"pending_deletion", &at}, {"active", nil}} {
		_, err := s.pool.Exec(t.Context(), "UPDATE organization SET state = $2, purge_after = $3 WHERE id = $1", s.acme, tc.state, tc.purge)
		require.NoError(t, err)
		state, all, me := states()
		assert.Equal(t, tc.state, state)
		assert.Equal(t, map[string]string{"Acme": tc.state, "Other": "active"}, all)
		if tc.purge == nil {
			assert.Nil(t, me.GetOrganizationPurgeAfter(), tc.state)
		} else {
			assert.Equal(t, at, me.GetOrganizationPurgeAfter().AsTime())
		}
	}
	_, err := s.auth().GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}
