package identity

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

func TestMailbox(t *testing.T) {
	for address, want := range map[string]string{
		"v@ok.test": "v@ok.test", "V@OK.test": "v@ok.test", "v+a+b@ok.test": "v@ok.test", "v.w@ok.test": "v.w@ok.test",
		"V.W+x@Gmail.com": "vw@gmail.com", "v.w@googlemail.com": "vw@gmail.com", "v.w@mail.gmail.com": "v.w@mail.gmail.com",
		"v@Bücher.example": "v@xn--bcher-kva.example", "v@xn--bcher-kva.example": "v@xn--bcher-kva.example",
	} {
		assert.Equal(t, want, mailbox(address), address)
	}
}

// hoursPass moves every counted letter d into the past.
func hoursPass(t *testing.T, sys *pgxpool.Pool, d time.Duration) {
	t.Helper()
	_, err := sys.Exec(t.Context(), "UPDATE rate_limit SET window_start = window_start - make_interval(secs => $1)", d.Seconds())
	require.NoError(t, err)
}

var againAt = regexp.MustCompile(`, possible again at (\S+): too many requests$`)

// requireTooMany expects the refusal text with a time about wait from now.
func requireTooMany(t *testing.T, err error, text string, wait time.Duration) {
	t.Helper()
	require.ErrorIs(t, err, apperr.ErrResourceExhausted)
	require.ErrorContains(t, err, text+", possible again at ")
	m := againAt.FindStringSubmatch(err.Error())
	require.Len(t, m, 2, err.Error())
	at, perr := time.Parse(time.RFC3339, m[1])
	require.NoError(t, perr)
	assert.InDelta(t, wait.Seconds(), time.Until(at).Seconds(), 90)
}

const (
	tooManyInvites = "too many invitations"
)

func (s *limitStand) inviteAs(ctx context.Context, email string) error {
	return s.svc.InviteMember(ctx, email, principal.RoleMember)
}

// invitesOf counts the invitations of orgID: links and events.
func (s *limitStand) invitesOf(orgID uuid.UUID) [2]int {
	return [2]int{count(s.t, s.pool, "SELECT count(*) FROM one_time_token WHERE kind = 'invite' AND org_id = $1", orgID),
		count(s.t, s.pool, "SELECT count(*) FROM audit_event WHERE action = 'member.invite' AND org_id = $1", orgID)}
}

// TestInviteLimitByPlan: an organization on the plan Free sends 10 invitations an hour, one
// on another plan or on an own installation 500; a refusal leaves no letter, link or event.
func TestInviteLimitByPlan(t *testing.T) {
	s := newLimitStand(t)
	s.planState(s.a, sdk.PlanFree)
	s.planState(s.b, sdk.PlanActive)
	for i := range InvitesFree {
		require.NoError(t, s.inviteAs(s.alice, fmt.Sprintf("free%d@example.com", i)), "invitation %d", i+1)
	}
	requireTooMany(t, s.inviteAs(s.alice, "free10@example.com"), tooManyInvites, time.Hour)
	assert.Equal(t, [2]int{10, 10}, s.invitesOf(s.a))
	assert.Len(t, s.mails.Of("invite"), 10)

	for i := range InvitesFree + 1 {
		require.NoError(t, s.inviteAs(s.olga, fmt.Sprintf("paid%d@example.com", i)), "the other organization, invitation %d", i+1)
	}
	fill := func(n int) {
		_, err := s.pool.Exec(t.Context(), `INSERT INTO rate_limit (key, window_start, count)
			SELECT 'sliding:invite:' || $1::uuid, now() - interval '1 minute' - make_interval(secs => i * 0.001), 1 FROM generate_series(1, $2::int) i`, s.b, n)
		require.NoError(t, err)
	}
	fill(InvitesPaid - (InvitesFree + 1) - 1)
	require.NoError(t, s.inviteAs(s.olga, "paid499@example.com"), "invitation 500")
	requireTooMany(t, s.inviteAs(s.olga, "paid500@example.com"), tooManyInvites, 59*time.Minute)

	hoursPass(t, s.pool, time.Hour)
	require.NoError(t, s.inviteAs(s.alice, "free10@example.com"), "an hour later")
	s.svc.cfg.PlanLimits = nil // an own installation
	for i := range InvitesFree {
		require.NoError(t, s.inviteAs(s.alice, fmt.Sprintf("own%d@example.com", i)), "own installation, invitation %d", i+2)
	}
}

// TestInviteLimitPerMailbox: letters to one mailbox count together for the plan Free, the
// sign-up and changes of an address; invitations of other plans have a count of their own.
func TestInviteLimitPerMailbox(t *testing.T) {
	s := newLimitStand(t)
	s.planState(s.a, sdk.PlanFree)
	third := seedOrg(t, s.pool, "third")
	seedUser(t, s.pool, third, "tina", principal.RoleOwner)
	s.planState(third, sdk.PlanFree)
	tina, _ := loginCtx(t, s.svc, "tina")

	ok, err := s.svc.AllowLetter(t.Context(), "Victim+signup@example.com")
	require.NoError(t, err)
	require.True(t, ok, "sign-up")
	require.NoError(t, s.inviteAs(s.alice, "victim@example.com"))
	require.NoError(t, s.inviteAs(tina, "victim+b@example.com"))
	requireTooMany(t, s.inviteAs(s.alice, "victim+c@example.com"), tooManyLetters, time.Hour)
	ok, err = s.svc.AllowLetter(t.Context(), "victim@example.com")
	require.NoError(t, err)
	require.False(t, ok, "sign-up")
	require.NoError(t, s.inviteAs(s.alice, "somebody.else@example.com"))

	for i := range LettersPerHour {
		require.NoError(t, s.inviteAs(s.olga, "victim@example.com"), "a paid plan, invitation %d", i+1)
	}
	requireTooMany(t, s.inviteAs(s.olga, "victim+z@example.com"), tooManyLetters, time.Hour)
	assert.Equal(t, [2]int{3, 3}, s.invitesOf(s.b))

	hoursPass(t, s.pool, time.Hour)
	for i := range LettersPerDay - LettersPerHour {
		require.NoError(t, s.inviteAs(s.alice, "victim@example.com"), "the next hour, invitation %d", i+4)
	}
	hoursPass(t, s.pool, time.Hour)
	requireTooMany(t, s.inviteAs(s.alice, "victim@example.com"), tooManyLetters, 22*time.Hour)
	require.NoError(t, s.svc.RequestPasswordReset(t.Context(), "alice@example.com"))
	hoursPass(t, s.pool, 22*time.Hour)
	require.NoError(t, s.inviteAs(s.alice, "victim@example.com"), "a day after the first letters")
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM rate_limit WHERE key LIKE '%victim%'"), "no address in the counters")
}

// TestInviteRefusedUsesNoLetter: an invitation refused by the plan, by the limit of the
// organization or for a name leaves the letters of the mailbox to others.
func TestInviteRefusedUsesNoLetter(t *testing.T) {
	s := newLimitStand(t)
	s.planState(s.a, sdk.PlanFree)
	letters := func() int {
		return count(t, s.pool, "SELECT count(*) FROM rate_limit WHERE key LIKE 'sliding:letters:%'")
	}
	s.setLimit(s.a, 1)
	for range 4 {
		require.ErrorIs(t, s.inviteAs(s.alice, "victim@example.com"), sdk.ErrLimitReached)
	}
	s.setLimit(s.a, 100)
	rename := func(query, name string, id uuid.UUID) {
		_, err := s.pool.Exec(t.Context(), query, name, id)
		require.NoError(t, err)
	}
	const person, org = "UPDATE users SET name = $1 WHERE id = $2", "UPDATE organization SET name = $1 WHERE id = $2"
	p, _ := principal.From(s.alice)
	rename(person, "Visit evil.com", p.UserID)
	require.ErrorIs(t, s.inviteAs(s.alice, "victim@example.com"), errInviterName)
	rename(person, "Alice", p.UserID)
	rename(org, "evil.com", s.a)
	require.ErrorIs(t, s.inviteAs(s.alice, "victim@example.com"), errInviteOrgName)
	assert.Zero(t, letters())
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM rate_limit WHERE key LIKE 'sliding:%'"), "nor an invitation of the organization")

	s.svc.cfg.PlanLimits = nil // an own installation
	require.NoError(t, s.inviteAs(s.alice, "victim@example.com"), "any name")
	s.forgetPlans()
	rename(org, "Acme", s.a)
	for i := range InvitesFree - 1 {
		require.NoError(t, s.inviteAs(s.alice, fmt.Sprintf("p%d@example.com", i)))
	}
	before := letters()
	for range 4 {
		requireTooMany(t, s.inviteAs(s.alice, "victim@example.com"), tooManyInvites, time.Hour)
	}
	assert.Equal(t, before, letters())
	require.NoError(t, s.inviteAs(s.olga, "victim@example.com"), "the other organization invites")
}

// TestLetterLimitAtOnce: of ten organizations that write to one mailbox at once, three do.
func TestLetterLimitAtOnce(t *testing.T) {
	svc, _, _ := newTestService(t)
	var sent atomic.Int32
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			ok, err := svc.AllowLetter(context.Background(), fmt.Sprintf("v+%d@example.com", i))
			assert.NoError(t, err)
			if ok {
				sent.Add(1)
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, LettersPerHour, sent.Load())
}

// TestLetterLimitStoreError: when the counters cannot be read nothing goes out.
func TestLetterLimitStoreError(t *testing.T) {
	s := newLimitStand(t)
	_, err := dbtest.OwnerPool(t, s.pool).Exec(t.Context(), "DROP TABLE rate_limit")
	require.NoError(t, err)
	err = s.inviteAs(s.alice, "bob@example.com")
	require.Error(t, err)
	assert.False(t, errors.Is(err, apperr.ErrResourceExhausted))
	ok, err := s.svc.AllowLetter(t.Context(), "bob@example.com")
	require.Error(t, err)
	assert.False(t, ok)
	assert.Empty(t, s.mails.Sent())
	assert.Equal(t, [2]int{}, s.invitesOf(s.a))
}

// TestInviteLimitLeavesProvisioning: past the limits a directory, a sign-in through a
// provider and the operator go on: the first two send no letter.
func TestInviteLimitLeavesProvisioning(t *testing.T) {
	s := newLimitStand(t)
	verifyDomain(t, s.pool, s.a, "example.com")
	s.planState(s.a, sdk.PlanFree)
	for i := range InvitesFree {
		require.NoError(t, s.inviteAs(s.alice, fmt.Sprintf("p%d@example.com", i)))
	}
	for range LettersPerHour {
		_, err := s.svc.AllowLetter(t.Context(), "bob@example.com")
		require.NoError(t, err)
	}
	requireTooMany(t, s.inviteAs(s.alice, "bob@example.com"), tooManyInvites, time.Hour)

	require.NoError(t, dbx.System(s.alice, s.svc.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		return s.svc.InviteOwner(s.alice, tx, s.a, "bob@example.com")
	}))
	_, created, err := provision(t, s.svc, s.pool, s.a, ProvisionInput{Email: "bob@example.com"})
	require.NoError(t, err)
	assert.True(t, created)
	ref := signupRef(s.pool, s.a, seedProvider(t, s.pool, s.a, "corp", true))
	_, err = extLogin(t, s.svc, ref, externalIn("sub-carol", "carol@example.com"))
	require.NoError(t, err)
}

// TestInviteOfMemberUsesNoLetter: whoever invites a member again leaves the letters of the
// mailbox and the invitations of the organization alone.
func TestInviteOfMemberUsesNoLetter(t *testing.T) {
	s := newLimitStand(t)
	verifyDomain(t, s.pool, s.a, "example.com")
	s.planState(s.a, sdk.PlanFree)
	s.planState(s.b, sdk.PlanFree)
	_, _, err := provision(t, s.svc, s.pool, s.a, ProvisionInput{Email: "victim@example.com"})
	require.NoError(t, err)
	for range LettersPerHour + 1 {
		require.ErrorIs(t, s.inviteAs(s.alice, "victim@example.com"), apperr.ErrAlreadyExists)
	}
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM rate_limit WHERE key LIKE 'sliding:%'"))
	require.NoError(t, s.inviteAs(s.olga, "victim@example.com"), "the other organization")
}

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
