package identity

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestEmailChangeLinkEndsWithMembership: removing the member from the
// organization the change was asked in, or revoking their sessions there,
// voids the link; the same in another organization of theirs does not.
func TestEmailChangeLinkEndsWithMembership(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, s passwordStand, org uuid.UUID, owner string){
		"removal": func(t *testing.T, s passwordStand, _ uuid.UUID, owner string) {
			ctx, _ := loginCtx(t, s.svc, owner)
			require.NoError(t, s.svc.RemoveMember(ctx, s.bob))
		},
		"first step of a removal": func(t *testing.T, s passwordStand, _ uuid.UUID, owner string) {
			ctx, _ := loginCtx(t, s.svc, owner)
			p, _ := principal.From(ctx)
			require.NoError(t, dbx.InOrg(ctx, s.svc.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error { return s.svc.beginRemoval(ctx, tx, p, s.bob) }))
		},
		"first step of a directory": func(t *testing.T, s passwordStand, org uuid.UUID, _ string) {
			require.NoError(t, dbx.InOrg(t.Context(), s.svc.pool, org, uuid.Nil, func(tx pgx.Tx) error {
				return s.svc.CloseAccess(t.Context(), tx, org, s.bob, ReasonSCIM, "scim:1")
			}))
		},
		"revoke": func(t *testing.T, s passwordStand, org uuid.UUID, _ string) {
			require.NoError(t, dbx.InOrg(context.Background(), s.svc.pool, org, uuid.Nil, func(tx pgx.Tx) error {
				return s.svc.RevokeSessions(context.Background(), tx, org, s.bob, ReasonSSF)
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPasswordStand(t)
			s.svc.SetDeprovisionDeps((&fakeDeps{}).deps())
			seedUser(t, s.pool, s.home, "hank", principal.RoleOwner)
			raw := requestEmailChange(s.ctx, t, s.svc, s.mails, nextEmail) // asked in s.org

			end(t, s, s.home, "hank")
			assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE kind = 'email_change' AND used_at IS NULL"),
				"control: the end in another organization keeps the link")
			end(t, s, s.org, "olga")
			require.ErrorIs(t, s.svc.ConfirmEmailChange(context.Background(), raw), errInvalidToken)
			assert.Equal(t, "bob@example.com", emailOf(t, s.pool, s.bob))
		})
	}
}

// pendingOf is the new email the profile of ctx's caller shows as waiting.
func pendingOf(ctx context.Context, t *testing.T, svc *Service) string {
	t.Helper()
	u, err := svc.Profile(ctx)
	require.NoError(t, err)
	return u.PendingEmail
}

// TestEmailChangePendingOnlyInItsOrganization: the waiting address shows in a
// session of the organization the change was asked in, not in a session of
// the user's other organization; the link works from anywhere.
func TestEmailChangePendingOnlyInItsOrganization(t *testing.T) {
	s := newPasswordStand(t)
	home := principal.With(context.Background(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.bob, s.home)))
	requestEmailChange(s.ctx, t, s.svc, s.mails, nextEmail) // asked in s.org

	assert.Equal(t, nextEmail, pendingOf(s.ctx, t, s.svc), "the organization of the request")
	assert.Empty(t, pendingOf(home, t, s.svc), "another organization of the user")
}
