package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// child creates a child organization of parent without a member.
func (s *limitStand) child(parent uuid.UUID, name string) uuid.UUID {
	s.t.Helper()
	id := createOrg(s.t, s.svc, name, uuid.Nil)
	_, err := s.pool.Exec(s.t.Context(), "UPDATE organization SET parent_id = $2 WHERE id = $1", id, parent)
	require.NoError(s.t, err)
	return id
}

func (s *limitStand) inviteOwner(ctx context.Context, org uuid.UUID, email string) error {
	return asInstance(ctx, s.svc, func(tx pgx.Tx) error { return s.svc.InviteOwner(ctx, tx, org, email) })
}

func (s *limitStand) reinvite(ctx context.Context, org uuid.UUID, email string) error {
	return asInstance(ctx, s.svc, func(tx pgx.Tx) error { return s.svc.ReinviteOwner(ctx, tx, org, email) })
}

// lastLink is the token of the newest letter.
func (s *limitStand) lastLink() string {
	s.t.Helper()
	sent := s.mails.Sent()
	require.NotEmpty(s.t, sent)
	raw, ok := strings.CutPrefix(sent[len(sent)-1].Data["url"], inviteURLPrefix)
	require.True(s.t, ok)
	return raw
}

// membersAndLinks are the memberships of org and its invitations that are not used.
func (s *limitStand) membersAndLinks(org uuid.UUID) [2]int {
	s.t.Helper()
	return [2]int{count(s.t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1", org),
		count(s.t, s.pool, "SELECT count(*) FROM one_time_token WHERE org_id = $1 AND kind = 'invite' AND used_at IS NULL", org)}
}

// TestAllowOwnerInvite: the letter to the owner of a child counts for the parent like its
// other invitations and for the mailbox like every letter; whoever is refused for another
// reason uses up nothing.
func TestAllowOwnerInvite(t *testing.T) {
	s := newLimitStand(t)
	s.planState(s.a, sdk.PlanFree)
	s.planState(s.b, sdk.PlanFree)
	seedUser(t, s.pool, s.a, "mia", principal.RoleMember)
	seedUser(t, s.pool, s.a, "adam", principal.RoleAdmin)
	member, _ := loginCtx(t, s.svc, "mia")
	admin, _ := loginCtx(t, s.svc, "adam")

	require.ErrorIs(t, s.svc.AllowOwnerInvite(member, "bob@example.com"), apperr.ErrPermissionDenied)
	require.ErrorIs(t, s.svc.AllowOwnerInvite(t.Context(), "bob@example.com"), apperr.ErrUnauthenticated)
	for _, email := range []string{"", "bob", "bob@", "Bob <bob@example.com>", "a@example.com, b@example.com", "bob@example.com\nBcc: x@example.com",
		"b\u00f6b@example.com", strings.Repeat("b", 250) + "@example.com"} {
		require.EqualError(t, s.svc.AllowOwnerInvite(admin, email), "a valid email is required: invalid argument", email)
	}
	rename := func(name string) {
		_, err := s.pool.Exec(t.Context(), "UPDATE users SET name = $1 WHERE login = 'adam'", name)
		require.NoError(t, err)
	}
	rename("Visit evil.com")
	require.ErrorIs(t, s.svc.AllowOwnerInvite(admin, "bob@example.com"), errInviterName)
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM rate_limit WHERE key LIKE 'sliding:%'"))
	rename("Adam")

	for i := range LettersPerHour {
		require.NoError(t, s.svc.AllowOwnerInvite(admin, fmt.Sprintf(" Bob+%d@Example.com ", i)))
	}
	requireTooMany(t, s.svc.AllowOwnerInvite(admin, "bob@example.com"), tooManyLetters, time.Hour)
	for i := range InvitesFree - LettersPerHour - 1 { // the refused letter counted for the parent
		require.NoError(t, s.svc.AllowOwnerInvite(s.alice, fmt.Sprintf("p%d@example.com", i)))
	}
	requireTooMany(t, s.svc.AllowOwnerInvite(admin, "new@example.com"), tooManyInvites, time.Hour)
	requireTooMany(t, s.inviteAs(s.alice, "new@example.com"), tooManyInvites, time.Hour)
	require.NoError(t, s.svc.AllowOwnerInvite(s.olga, "new@example.com"), "the other organization")
	assert.Empty(t, s.mails.Sent())

	ctx, cancel := context.WithCancel(s.olga)
	s.onPlan = func(context.Context) error { cancel(); return nil } // the caller hangs up before the count
	s.plans.Invalidate(s.b)
	require.NoError(t, s.svc.AllowOwnerInvite(ctx, "newer@example.com"))
	require.Error(t, ctx.Err(), "control")

	rename("Visit evil.com")
	s.svc.cfg.PlanLimits = nil // an own installation
	require.NoError(t, s.svc.AllowOwnerInvite(admin, "new@example.com"), "any name")

	_, err := s.pool.Exec(t.Context(), "DELETE FROM membership WHERE org_id = $1 AND user_id = (SELECT id FROM users WHERE login = 'adam')", s.a)
	require.NoError(t, err)
	require.ErrorIs(t, s.svc.AllowOwnerInvite(admin, "new@example.com"), apperr.ErrPermissionDenied, "the caller has left the parent")
}

// TestReinviteOwner: another invitation ends the link of every one before it, whatever its
// address; whoever accepts the new one owns the organization, and then nobody outside it
// invites. The invitations of another organization stay.
func TestReinviteOwner(t *testing.T) {
	s := newLimitStand(t)
	child, other := s.child(s.a, "Child"), s.child(s.b, "Child of B")
	require.NoError(t, s.inviteOwner(s.olga, other, "zoe@example.com"))
	otherLink := s.lastLink()
	var old []string
	for _, email := range []string{"typo@example.com", "bob@example.com"} {
		require.NoError(t, s.inviteOwner(s.alice, child, email))
		old = append(old, s.lastLink())
	}
	_, err := s.pool.Exec(t.Context(), "UPDATE one_time_token SET expires_at = now() WHERE org_id = $1 AND email = 'typo@example.com'", child)
	require.NoError(t, err)

	require.NoError(t, s.reinvite(s.alice, child, " Bob@Example.com "))
	link, letter := s.lastLink(), s.mails.Sent()[len(s.mails.Sent())-1]
	assert.Equal(t, []string{"bob@example.com", "Child", "alice"}, []string{letter.To, letter.Data["org"], letter.Data["inviter"]})
	assert.Equal(t, [2]int{0, 1}, s.membersAndLinks(child))
	assert.Equal(t, 3, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'member.invite' AND data->>'role' = 'owner'", child))
	for _, raw := range append(old, "unknown") {
		require.EqualError(t, s.accept(raw, "bob"), errInvalidToken.Error())
	}

	check := func(org uuid.UUID) error {
		return asInstance(t.Context(), s.svc, func(tx pgx.Tx) error { return s.svc.CheckReinvite(t.Context(), tx, org) })
	}
	require.NoError(t, check(child))
	refused := func(want error, ctx context.Context, org uuid.UUID) {
		t.Helper()
		if !errors.Is(want, apperr.ErrUnauthenticated) {
			require.ErrorIs(t, check(org), want, "before the letter counts")
		}
		sent, before := len(s.mails.Sent()), s.state()
		require.ErrorIs(t, s.reinvite(ctx, org, "eve@example.com"), want)
		assert.Equal(t, before, s.state())
		assert.Len(t, s.mails.Sent(), sent)
	}
	refused(apperr.ErrNotFound, s.alice, uuid.New())
	refused(apperr.ErrUnauthenticated, t.Context(), child)
	for state, want := range map[string]error{"state = 'suspended', purge_after = NULL": orgstate.ErrSuspended,
		"state = 'pending_deletion', purge_after = now() + interval '30 days'": orgstate.ErrPendingDeletion} {
		_, err := s.pool.Exec(t.Context(), "UPDATE organization SET "+state+" WHERE id = $1", child)
		require.NoError(t, err)
		refused(want, s.alice, child)
	}
	_, err = s.pool.Exec(t.Context(), "UPDATE organization SET state = 'active', purge_after = NULL WHERE id = $1", child)
	require.NoError(t, err)

	require.NoError(t, s.accept(link, "bob"))
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND role = 'owner'", child))
	refused(errHasMembers, s.alice, child)
	_, err = s.pool.Exec(t.Context(), "UPDATE membership SET disabled_at = now(), disabled_reason = 'manual' WHERE org_id = $1", child)
	require.NoError(t, err)
	refused(errHasMembers, s.alice, child)

	assert.Equal(t, [2]int{0, 1}, s.membersAndLinks(other))
	require.NoError(t, s.accept(otherLink, "zoe"))
}
