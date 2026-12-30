package identity

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// TestAcceptInviteDuringNewEmail: a signed-in user accepts an invitation while
// the account changes: once the address is no longer theirs, the invitation to
// it is refused and stays unspent; a new password does not matter.
func TestAcceptInviteDuringNewEmail(t *testing.T) {
	for change, refused := range map[string]error{"new password": nil, "new email": apperr.ErrPermissionDenied} {
		t.Run(change, func(t *testing.T) {
			s := newPasswordStand(t)
			other := seedOrg(t, s.pool, "Other")
			var raw string
			require.NoError(t, asInstance(t.Context(), s.svc, func(tx pgx.Tx) (err error) {
				raw, err = issueToken(t.Context(), newStore(tx), tokenInvite, tokenClaims{OrgID: &other, Email: "bob@example.com", Role: principal.RoleMember})
				return err
			}))
			first, second := dbtest.InOrder(t, s.pool, accountChanges[change].prepare(t, s),
				func() error { _, err := s.svc.AcceptInvite(s.ctx, AcceptInput{Token: raw}, "test"); return err }, cliGate, s.cli)
			require.NoError(t, first)
			joined := count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1", other)
			unspent := count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE kind = 'invite' AND used_at IS NULL")
			if refused == nil {
				require.NoError(t, second, "positive control: the address stays")
				assert.Equal(t, []int{1, 0}, []int{joined, unspent})
				return
			}
			require.ErrorIs(t, second, refused)
			assert.Equal(t, []int{0, 1}, []int{joined, unspent})
		})
	}
}

// TestLastPlaceEveryWay: one place is left and people come in by every way at
// once: exactly one of them gets in, the others hit the limit.
func TestLastPlaceEveryWay(t *testing.T) {
	s := newLimitStand(t)
	verifyDomain(t, s.pool, s.a, "example.com")
	raw := invite(s.alice, t, s.svc, s.mails, "ann@example.com", principal.RoleMember)
	ref := signupRef(s.pool, s.a, seedProvider(t, s.pool, s.a, "corp", true))
	bob, carol := disabledUser(t, s.pool, s.a, "bob", principal.RoleMember), disabledUser(t, s.pool, s.a, "carol", principal.RoleMember)
	alice, err := principal.Require(s.alice)
	require.NoError(t, err)
	reactivate := func(tx pgx.Tx, user uuid.UUID) error { return s.svc.Reactivate(t.Context(), tx, s.a, user, "scim:x") }
	ways := map[string]func() error{
		"invitation": func() error { return s.accept(raw, "ann") },
		"provider login": func() error {
			_, err := extLogin(t, s.svc, ref, externalIn("sub-dave", "dave@example.com"))
			return err
		},
		"provisioning": func() error { // as SCIM creates a user
			return dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
				id, _, err := s.svc.Provision(t.Context(), tx, s.a, ProvisionInput{Email: "erin@example.com"})
				if err != nil {
					return err
				}
				return reactivate(tx, id)
			})
		},
		"reactivation by a module": func() error {
			return dbx.InOrg(t.Context(), s.svc.pool, s.a, uuid.Nil, func(tx pgx.Tx) error { return reactivate(tx, bob) })
		},
		"reactivation by an administrator": func() error { return s.svc.ReactivateMember(t.Context(), alice, carol) },
	}
	s.room(1)
	places := s.people(s.a) + 1

	joined := s.together(ways)
	assert.Len(t, joined, 1, "%v", joined)
	assert.Equal(t, places, s.people(s.a))
}

// together runs ways at once, held at the limit of a until each has reached it,
// and returns those that succeed; the others must hit the limit. A way that
// ends before does not ask for a place.
func (s *limitStand) together(ways map[string]func() error) (joined []string) {
	s.t.Helper()
	gate, err := s.pool.Begin(s.t.Context())
	require.NoError(s.t, err)
	defer gate.Rollback(s.t.Context()) //nolint:errcheck // a no-op after Commit
	_, err = gate.Exec(s.t.Context(), limitLock, s.a)
	require.NoError(s.t, err)

	type result struct {
		way string
		err error
	}
	results := make(chan result, len(ways))
	for way, enter := range ways {
		go func() { results <- result{way, enter()} }()
	}
	login := dbtest.LoginPool(s.t, s.pool)                    // sees the wait events of the other connections
	held := min(len(ways), int(s.svc.pool.Config().MaxConns)) // the rest waits for a connection
	require.Eventually(s.t, func() bool {
		return len(results)+count(s.t, login, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`) >= held
	}, 30*time.Second, 10*time.Millisecond)
	assert.Empty(s.t, results, "everybody waits for the limit")
	require.NoError(s.t, gate.Commit(s.t.Context()))
	for range ways {
		r := <-results
		if r.err == nil {
			joined = append(joined, r.way)
			continue
		}
		assert.ErrorIs(s.t, r.err, sdk.ErrLimitReached, r.way)
	}
	return joined
}
