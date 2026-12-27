package identity

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestDeletionLetterLimit: accounts that a provider made for the mailbox of a stranger get
// three letters about their deletion in an hour together, with no web address in the name. The
// letter to a proved address has a count of its own, which nobody else uses up.
func TestDeletionLetterLimit(t *testing.T) {
	s := newLimitStand(t)
	verifyDomain(t, s.pool, s.a, "example.com")
	ref := signupRef(s.pool, s.a, seedProvider(t, s.pool, s.a, "corp", true))
	person := func(email string) context.Context {
		in := externalIn("sub-"+email, email)
		in.Name = "Visit evil.com"
		token, err := extLogin(t, s.svc, ref, in)
		require.NoError(t, err)
		return principal.With(t.Context(), sessionOf(t, s.svc, token))
	}
	first, second := person("victim@example.com"), person("victim+2@example.com")
	// the verified domain has proved the addresses with the sign-in; SCIM makes accounts without that
	_, err := s.pool.Exec(t.Context(), "UPDATE users SET email_verified_at = NULL WHERE email LIKE 'victim%'")
	require.NoError(t, err)
	for range LettersPerHour {
		require.NoError(t, s.svc.RequestAccountDeletion(first))
	}
	requireTooMany(t, s.svc.RequestAccountDeletion(second), tooManyLetters, time.Hour)
	sent := s.mails.Of("account_deletion")
	require.Len(t, sent, LettersPerHour)
	assert.Equal(t, "victim", sent[0].Data["name"])
	require.NoError(t, s.inviteAs(s.olga, "victim@example.com"), "the other organization")

	_, err = s.pool.Exec(t.Context(), "UPDATE users SET email_verified_at = now() WHERE email = 'victim+2@example.com'")
	require.NoError(t, err)
	for range LettersPerHour - 1 { // the refused one has counted for the account
		require.NoError(t, s.svc.RequestAccountDeletion(second), "a proved address")
	}
	requireTooMany(t, s.svc.RequestAccountDeletion(second), tooManyLetters, time.Hour)
}

// TestRefusedDeletionUsesNoLetter: a sole owner, who cannot delete the account, can ask again
// right after another owner has come.
func TestRefusedDeletionUsesNoLetter(t *testing.T) {
	s := newLimitStand(t)
	for range LettersPerHour + 1 {
		require.ErrorIs(t, s.svc.RequestAccountDeletion(s.alice), apperr.ErrFailedPrecondition)
	}
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM rate_limit WHERE key LIKE 'sliding:%'"))
	seedUser(t, s.pool, s.a, "bob", principal.RoleOwner)
	require.NoError(t, s.svc.RequestAccountDeletion(s.alice))
}

// TestDeletionCountsInItsPlace: a request for the deletion keeps its place while the letter
// counts, so that one that has counted never gives up behind the other requests of the person.
func TestDeletionCountsInItsPlace(t *testing.T) {
	s := newLimitStand(t)
	bob := seedUser(t, s.pool, s.a, "bob", principal.RoleMember)
	ctx, _ := loginCtx(t, s.svc, "bob")
	place := func(who uuid.UUID) error {
		short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		return s.svc.changes.Do(short, []uuid.UUID{who}, func() error { return nil })
	}
	require.NoError(t, place(bob), "control")
	err := lockedDuring(t, s.pool, func() error { return s.svc.RequestAccountDeletion(ctx) }, "",
		lock("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "sliding:account_deletion:"+bob.String()),
		func(pgx.Tx) error {
			require.ErrorIs(t, place(bob), context.DeadlineExceeded)
			return nil
		})
	require.NoError(t, err)
	assert.Len(t, s.mails.Of("account_deletion"), 1)
}

// hangUp is a queue whose caller goes away while the letter is queued.
type hangUp struct {
	dbtest.Mails
	cancel context.CancelFunc
}

func (q *hangUp) EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error {
	q.cancel()
	return q.Mails.EnqueueTx(ctx, tx, to, template, data)
}

// TestCountedLetterGoes: a caller who hangs up after the letter has counted does not keep it
// from going out.
func TestCountedLetterGoes(t *testing.T) {
	s := newLimitStand(t)
	seedUser(t, s.pool, s.a, "bob", principal.RoleOwner)
	for kind, ask := range map[string]func(ctx context.Context) error{
		"invite": func(ctx context.Context) error { return s.inviteAs(ctx, "new@example.com") },
		"email_change": func(ctx context.Context) error {
			_, err := s.svc.UpdateProfile(ctx, "Alice", "alice2@example.com", testPassword)
			return err
		},
		"account_deletion": s.svc.RequestAccountDeletion,
	} {
		ctx, cancel := context.WithCancel(s.alice)
		s.svc.emails = &hangUp{cancel: cancel}
		require.NoError(t, ask(ctx), kind)
		require.Error(t, ctx.Err(), "control")
		assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE kind = $1 AND used_at IS NULL", kind), kind)
	}
}
