package identity

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// entry is one way in to an organization; want is its refusal of an expired member.
type entry struct {
	call func() error
	want error
}

// entries are the ways of staff in to the customer's organization with what was
// made while the access lasted. None of them spends what it uses, so each can be
// asked again.
func (s supportStand) entries(t *testing.T) map[string]entry {
	t.Helper()
	ctx := context.Background()
	cookie, inHome := sessionIn(t, s.svc, s.pool, s.staff, s.customer), sessionIn(t, s.svc, s.pool, s.staff, s.home)
	access := s.cliLogin(t, s.customer, s.staff).AccessToken
	line, _ := newEd25519(t, "")
	key, err := s.svc.AddSSHKey(principal.With(ctx, sessionOf(t, s.svc, inHome)), "k-"+uuid.NewString(), line)
	require.NoError(t, err)
	cert := sshca.Identity{OrgID: s.customer, UserID: s.staff, CLISessionID: s.asBearer(t, access, "").CLISessionID, Login: "staff"}
	inTx := func(fn func(tx pgx.Tx) error) error {
		return dbx.System(ctx, s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
			if err := fn(tx); err != nil {
				return err
			}
			return errRollback
		})
	}
	return map[string]entry{
		"cookie":           {func() error { _, err := s.svc.AuthenticateSession(ctx, cookie); return err }, apperr.ErrUnauthenticated},
		"access token":     {func() error { return s.bearerCall(access) }, apperr.ErrUnauthenticated},
		"Membership":       {func() error { _, err := s.svc.Membership(ctx, s.customer, s.staff); return err }, apperr.ErrNotFound},
		"SSH key":          {func() error { _, err := s.svc.LookupSSHKey(ctx, s.customer, key.FingerprintSHA256); return err }, apperr.ErrNotFound},
		"login of a relay": {func() error { _, err := s.svc.LookupLogin(ctx, s.customer, "staff"); return err }, apperr.ErrNotFound},
		"SSH certificate":  {func() error { _, err := s.svc.AuthenticateCert(ctx, s.customer, cert); return err }, apperr.ErrNotFound},
		"new session": {func() error {
			return inTx(func(tx pgx.Tx) error {
				_, err := s.svc.createSession(ctx, newStore(tx), s.staff, s.customer, false, "ua")
				return err
			})
		}, ErrMembershipDisabled},
		"lock of a sign-in": {func() error {
			return inTx(func(tx pgx.Tx) error {
				_, err := lockLoginMember(ctx, newStore(tx), s.customer, s.staff, uuid.Nil)
				return err
			})
		}, ErrMembershipDisabled},
		"switch": {func() error {
			s.exec(t, "UPDATE user_session SET mfa_at = now() WHERE org_id = $1", s.home)
			return inTx(func(tx pgx.Tx) error {
				_, err := s.svc.switchSession(ctx, tx, sessionOf(t, s.svc, inHome), s.customer, "ua")
				return err
			})
		}, errOrgNotFound},
		"verified email": {func() error {
			return inTx(func(tx pgx.Tx) error {
				_, ok, err := s.svc.UserByVerifiedEmail(ctx, tx, s.customer, staffEmail)
				if err == nil && !ok {
					err = apperr.ErrNotFound
				}
				return err
			})
		}, apperr.ErrNotFound},
	}
}

var errRollback = errors.New("rollback")

// bearerCall is a call of the API with the access token.
func (s supportStand) bearerCall(token string) error {
	_, err := s.auth().GetSession(context.Background(), bearer(&werbotv1.GetSessionRequest{}, token))
	if connect.CodeOf(err) == connect.CodeUnauthenticated {
		return apperr.ErrUnauthenticated
	}
	return err
}

func (s supportStand) checkOpen(t *testing.T, entries map[string]entry, why string) {
	t.Helper()
	for name, e := range entries {
		if err := e.call(); !errors.Is(err, errRollback) {
			require.NoError(t, err, "%s: %s", why, name)
		}
	}
}

func (s supportStand) checkClosed(t *testing.T, entries map[string]entry, why string) {
	t.Helper()
	for name, e := range entries {
		assert.ErrorIs(t, e.call(), e.want, "%s: %s", why, name)
	}
}

// organizations are the names staff can open.
func (s supportStand) organizations(t *testing.T) (names []string) {
	t.Helper()
	p := sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.staff, s.home))
	mine, err := s.svc.ListMyOrganizations(principal.With(t.Context(), p))
	require.NoError(t, err)
	for _, o := range mine.Organizations {
		names = append(names, o.Name)
	}
	return names
}

// TestExpiredSupportMemberEntryPoints: once the time is up nothing lets staff in,
// though nobody has removed the membership: neither what was made during the access
// nor the SSH key the account had before. The organization of staff and the members
// of the customer notice nothing.
func TestExpiredSupportMemberEntryPoints(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	entries := s.entries(t)
	s.checkOpen(t, entries, "control")
	require.Equal(t, []string{"Customer", "Home"}, s.organizations(t))
	denied := func() []uuid.UUID {
		ids, err := s.svc.DisabledMembers(t.Context(), s.customer, nil)
		require.NoError(t, err)
		return ids
	}
	require.Empty(t, denied())

	s.expire(t)
	s.checkClosed(t, entries, "expired")
	assert.Equal(t, []string{"Home"}, s.organizations(t))
	assert.Equal(t, []uuid.UUID{s.staff}, denied(), "a policy denies an expired member")
	assert.Equal(t, 1, s.members(t), "nothing has removed the membership")

	_, err := s.svc.Membership(t.Context(), s.home, s.staff)
	require.NoError(t, err)
	assert.True(t, liveSession(t, s.svc, sessionIn(t, s.svc, s.pool, s.olga, s.customer)))
}

// TestNothingOutlivesSupportAccess: what was made during an access is of no use
// after it, nor in a later one of the same person; only the account's own SSH key
// and login name a member again then.
func TestNothingOutlivesSupportAccess(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	entries := s.entries(t)
	s.checkOpen(t, entries, "control")
	require.NoError(t, s.end(s.request))
	s.checkClosed(t, entries, "ended")

	s.grant(t, s.again(t))
	for _, name := range []string{"Membership", "SSH key", "login of a relay", "new session", "lock of a sign-in", "switch", "verified email"} {
		s.checkOpen(t, map[string]entry{name: entries[name]}, "control: the second access")
		delete(entries, name)
	}
	assert.Len(t, entries, 3)
	s.checkClosed(t, entries, "the second access")
}

// TestPrincipalSupportRequestID: the principal of a temporary member names the
// request, whatever signed in; that of a regular one does not.
func TestPrincipalSupportRequestID(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	principals := func(org, user uuid.UUID) []principal.Principal {
		cli, ok := whoami(t, s.srv, bearerHeader(s.cliLogin(t, org, user).AccessToken))
		require.True(t, ok)
		return []principal.Principal{sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, user, org)), cli}
	}
	for _, p := range principals(s.customer, s.staff) {
		require.NotNil(t, p.SupportRequestID, p.AuthMethod)
		assert.Equal(t, s.request, *p.SupportRequestID, p.AuthMethod)
		assert.Equal(t, principal.RoleAdmin, p.Role, p.AuthMethod)
	}
	for _, p := range append(principals(s.home, s.staff), principals(s.customer, s.olga)...) {
		assert.Nil(t, p.SupportRequestID, p.AuthMethod)
	}
}
