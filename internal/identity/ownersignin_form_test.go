package identity

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// verify makes example.com, the domain of everybody here, a verified one of org, and of no
// other organization.
func (s *ownerStand) verify(t *testing.T, org uuid.UUID) {
	t.Helper()
	s.exec(t, "DELETE FROM org_domain")
	s.exec(t, "INSERT INTO org_domain (org_id, domain, token, verified_at) VALUES ($1, 'example.com', repeat('x', 43), now())", org)
}

// home makes alice a member of B, which verified the domain of the email.
func (s *ownerStand) home(t *testing.T) {
	t.Helper()
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.b, s.alice)
	s.verify(t, s.b)
}

// purging puts B on the way to its purge.
func (s *ownerStand) purging(t *testing.T) {
	t.Helper()
	s.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '7 days' WHERE id = $1", s.b)
}

// form gives org a provider with a form on the login page.
func (s *ownerStand) form(org uuid.UUID) uuid.UUID {
	info := sdk.IdPInfo{ID: uuid.New(), Kind: "dir", Name: "Directory", Password: true}
	s.conn.of[org] = []sdk.IdPInfo{info}
	return info.ID
}

// TestOwnerSignsInAsLoginPage is TestOwnerSignsInAsSignIn for a provider with a form: an owner
// counts exactly when the login page shows a form for the email that opens a session.
func TestOwnerSignsInAsLoginPage(t *testing.T) {
	var counted int
	for i := range 1 << 3 {
		only, home, disabled := i&1 != 0, i&2 != 0, i&4 != 0
		for _, verified := range []string{"nobody", "A", "B"} {
			if only && (home || verified == "B") {
				continue // there is no B
			}
			t.Run(fmt.Sprintf("only=%t home=%t disabled=%t verified by %s", only, home, disabled, verified), func(t *testing.T) {
				s := newOwnerStand(t)
				s.exec(t, "DELETE FROM users WHERE id IN ($1, $2)", s.alice, s.bob)
				s.exec(t, "UPDATE idp_oidc SET enabled = false")
				carl := seedUser(t, s.pool, s.org, "carl", principal.RoleOwner)
				s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", carl)
				if only {
					s.exec(t, "DELETE FROM organization WHERE id = $1", s.b)
				}
				if home {
					s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.b, carl)
				}
				if disabled {
					s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", s.org, carl)
				}
				orgs := map[string]uuid.UUID{"A": s.org, "B": s.b}
				if org, ok := orgs[verified]; ok {
					s.verify(t, org)
				}
				of := map[uuid.UUID]uuid.UUID{s.form(s.org): s.org, s.form(s.b): s.b}

				methods, err := s.svc.StartLogin(t.Context(), "carl@example.com")
				require.NoError(t, err)
				var want bool
				for _, m := range methods {
					if m.Password {
						ref := linkRef(s.pool, of[m.IdPID], m.IdPID)
						ref.Password = true
						ref.Lookup = func(context.Context, string) (uuid.UUID, bool, error) { return uuid.Nil, false, nil }
						ref.Link = func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil } // the row is one of idp_oidc
						token, err := extLogin(t, s.svc, ref, externalIn("sub", "carl@example.com"))
						want = s.opens(t, token, err) || want
					}
				}
				got := s.signsIn(t)
				assert.Equal(t, want, got)
				if got {
					counted++
				}
			})
		}
	}
	assert.Equal(t, 5, counted, "of 8 with an enabled owner: the only organization, with and without its domain; A with the domain, with and without a home; the home with the domain")
}

// TestFormProviderIsTheLastWayIn: a provider with a form counts, for the refusal and for the
// command of the operator, while the organization has the domain of an active owner. A change
// of the domain is not refused, and then the command is open.
func TestFormProviderIsTheLastWayIn(t *testing.T) {
	s := newLockedOutStand(t)
	s.exec(t, "UPDATE idp_oidc SET enabled = true WHERE id = $1", s.idp)
	form := s.form(s.org)
	before := s.state(t)
	require.ErrorIs(t, s.off(), ErrNoOwnerSignIn, "the login page shows the form to nobody")
	s.verify(t, s.b)
	require.ErrorIs(t, s.off(), ErrNoOwnerSignIn, "the domain is of B")
	s.verify(t, s.org)
	s.exec(t, "UPDATE users SET email = login || '@other.test' WHERE id = $1", s.alice)
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", s.bob)
	require.ErrorIs(t, s.off(), ErrNoOwnerSignIn, "the domain of a disabled owner")
	s.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE user_id = $1", s.bob)
	assert.Equal(t, before, s.state(t))
	require.NoError(t, s.off(), "the domain of an active owner")

	none := func(pgx.Tx) error { return nil }
	require.ErrorIs(t, s.svc.WithdrawProvider(s.as(s.alice), s.org, form, none), ErrNoOwnerSignIn, "it is the last way in")
	_, err := s.invite("nina@example.com")
	require.ErrorIs(t, err, errOwnerSignsIn)
	for name, sql := range map[string]string{"the domain is not verified any more": "UPDATE org_domain SET verified_at = NULL", "the domain is deleted": "DELETE FROM org_domain"} {
		s.verify(t, s.org)
		s.exec(t, sql)
		_, err = s.invite("nina@example.com")
		require.NoError(t, err, name)
	}
	require.NoError(t, s.svc.WithdrawProvider(s.as(s.alice), s.org, form, none), "nobody signs in with it")
}

// TestFormProviderByDomainOfTheEmail: the domain of an owner's email is compared in the form
// in which StartLogin looks for it.
func TestFormProviderByDomainOfTheEmail(t *testing.T) {
	s := newLockedOutStand(t)
	s.form(s.org)
	s.exec(t, "INSERT INTO org_domain (org_id, domain, token, verified_at) VALUES ($1, 'xn--bcher-kva.example', repeat('x', 43), now())", s.org)
	assert.False(t, s.signsIn(t), "nobody has it")
	s.exec(t, "UPDATE users SET email = 'alice@bücher.example' WHERE id = $1", s.alice)
	assert.True(t, s.signsIn(t))
}

// TestEveryConnectorIsAsked: a connector with a form that nobody gets does not end the search.
func TestEveryConnectorIsAsked(t *testing.T) {
	first := &listerFake{formConnectorFake: formConnectorFake{kind: "aaa"}, of: map[uuid.UUID][]sdk.IdPInfo{}}
	s := newOwnerStand(t, first)
	s.exec(t, "UPDATE users SET password_hash = ''")
	s.exec(t, "UPDATE idp_oidc SET enabled = false")
	first.of[s.org] = []sdk.IdPInfo{{ID: uuid.New(), Password: true}}
	assert.False(t, s.signsIn(t), "nobody gets the form")
	s.conn.of[s.org] = []sdk.IdPInfo{{ID: uuid.New()}}
	assert.True(t, s.signsIn(t), "the second one redirects")
}
