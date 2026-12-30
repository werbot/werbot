package identity

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// takenStand has alice in Acme and bob in Other, and the kinds of an address that alice may
// ask for: only the first can be used.
type takenStand struct {
	svc         *Service
	pool        *pgxpool.Pool
	mails       *dbtest.Mails
	acme, other uuid.UUID
	alice, bob  uuid.UUID
	ctx         context.Context
}

var askedAddresses = map[string]string{"free": "new@example.com", "taken": "bob@example.com", "domain of another organization": "new@other.example"}

func newTakenStand(t *testing.T) takenStand {
	t.Helper()
	s := takenStand{}
	s.svc, s.pool, s.mails = newTestService(t)
	s.acme, s.other = seedOrg(t, s.pool, "Acme"), seedOrg(t, s.pool, "Other")
	s.alice = seedUser(t, s.pool, s.acme, "alice", principal.RoleOwner)
	s.bob = seedUser(t, s.pool, s.other, "bob", principal.RoleOwner)
	verifyDomain(t, s.pool, s.other, "other.example")
	s.ctx, _ = loginCtx(t, s.svc, "alice")
	return s
}

func (s takenStand) ask(email string) error {
	_, err := s.svc.UpdateProfile(s.ctx, "Alice", email, testPassword)
	return err
}

// TestEmailChangeTellsNothing: the answer, the profile, the events and what a later answer
// says are the same whether or not the address can be used.
func TestEmailChangeTellsNothing(t *testing.T) {
	seen := map[string][]string{}
	for kind, email := range askedAddresses {
		s := newTakenStand(t)
		h := NewHandler(s.svc)
		bobBefore := count(t, s.pool, "SELECT count(*) FROM audit_event WHERE org_id = $1", s.other)
		note := func(what string, msg any, err error) {
			seen[kind] = append(seen[kind], strings.ReplaceAll(fmt.Sprintf("%s: %v %v", what, msg, connect.CodeOf(err)), email, "<address>"))
		}
		for i := range LettersPerHour + 1 {
			res, err := h.UpdateProfile(s.ctx, connect.NewRequest(&werbotv1.UpdateProfileRequest{Name: "Alice", Email: email, CurrentPassword: testPassword}))
			if err != nil {
				note("refused", fmt.Sprint(i, " ", againAt.ReplaceAllString(err.Error(), " <time>")), err)
				continue
			}
			res.Msg.User.Id, res.Msg.User.CreatedAt = "", nil
			raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(res.Msg)
			require.NoError(t, err)
			note("answer", strings.ReplaceAll(string(raw), " ", ""), err)
		}
		note("pending", pendingOf(s.ctx, t, s.svc), nil)
		note("events", []int{count(t, s.pool, "SELECT count(*) FROM audit_event WHERE org_id = $1", s.acme),
			count(t, s.pool, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'profile.update' AND data = '{"email_change_requested": true}'`, s.acme),
			count(t, s.pool, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND data::text LIKE '%' || $2 || '%'", s.acme, email)}, nil)
		note("lives", count(t, s.pool, `SELECT count(*) FROM one_time_token WHERE kind = 'email_change' AND used_at IS NULL AND expires_at - created_at = interval '1 hour'`), nil)
		_, err := s.pool.Exec(t.Context(), "UPDATE one_time_token SET expires_at = now() WHERE kind = 'email_change'")
		require.NoError(t, err)
		note("an hour later", pendingOf(s.ctx, t, s.svc), nil)

		assert.Len(t, s.mails.Sent(), LettersPerHour, "a letter for each request, whoever gets it")
		assert.Equal(t, bobBefore, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE org_id = $1", s.other), "the other organization")
		assert.Equal(t, "bob@example.com", emailOf(t, s.pool, s.bob))
	}
	require.Contains(t, seen["free"][0], `"pending_email":"<address>"`, "the person sees what goes on")
	require.Contains(t, seen["free"][LettersPerHour], tooManyLetters+" <time>")
	for kind := range askedAddresses {
		assert.Equal(t, seen["free"], seen[kind], kind)
	}
}

// TestEmailTakenLetter: the owner of the address hears of the request, but not from whom, and
// gets no link; the letter with a link does not name the account either.
func TestEmailTakenLetter(t *testing.T) {
	s := newTakenStand(t)
	require.NoError(t, s.ask("bob@example.com"))
	require.NoError(t, s.ask("new@example.com"))
	sent := s.mails.Sent()
	require.Len(t, sent, 2)
	assert.Equal(t, dbtest.Mail{To: "bob@example.com", Template: "email_taken"}, sent[0])
	assert.Equal(t, "new@example.com", sent[1].To)
	assert.Equal(t, []string{"url"}, slices.Collect(maps.Keys(sent[1].Data)), "nothing but the link")
}

// TestEmailChangeLimits: an account asks 5 times an hour, whatever the addresses are; the
// mailbox limit counts what others sent there, and neither stops a password reset.
func TestEmailChangeLimits(t *testing.T) {
	const tooManyChanges = "too many changes of the email"
	s := newTakenStand(t)
	for i := range EmailChanges {
		require.NoError(t, s.ask([]string{"bob@example.com", "n@x.example"}[i%2]), "request %d", i+1)
	}
	for _, email := range []string{"bob@example.com", "free@example.com"} {
		requireTooMany(t, s.ask(email), tooManyChanges, time.Hour)
	}
	require.NoError(t, s.ask("alice@example.com"), "the same email is no change")
	carolOrg := seedOrg(t, s.pool, "Third")
	seedUser(t, s.pool, carolOrg, "carol", principal.RoleOwner)
	carol, _ := loginCtx(t, s.svc, "carol")
	_, err := s.svc.UpdateProfile(carol, "Carol", "bob@example.com", "wrong password!")
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.Equal(t, 5, count(t, s.pool, "SELECT count(*) FROM rate_limit WHERE key LIKE 'sliding:letters:%'"), "a wrong password counts nothing")

	s.mails.Reset()
	for range LettersPerHour {
		require.NoError(t, s.svc.RequestPasswordReset(t.Context(), "bob@example.com"), "the owner of the address asks for a reset")
	}
	assert.Equal(t, []string{"bob@example.com", "bob@example.com", "bob@example.com"}, s.mails.To("password_reset"))
	require.ErrorIs(t, s.svc.RequestPasswordReset(t.Context(), "bob@example.com"), apperr.ErrResourceExhausted, "a reset has a limit of its own")
	ok, err := s.svc.AllowLetter(t.Context(), "bob@example.com") // the 3 requests of alice, not the 3 resets
	require.NoError(t, err)
	assert.False(t, ok)
}

// TestCancelEmailChange: the person ends the waiting change of either kind; the link is void
// then, and a change of somebody else stays.
func TestCancelEmailChange(t *testing.T) {
	for kind, email := range askedAddresses {
		s := newTakenStand(t)
		bob, _ := loginCtx(t, s.svc, "bob")
		_, err := s.svc.UpdateProfile(bob, "Bob", "bob2@example.com", testPassword)
		require.NoError(t, err)
		require.NoError(t, s.svc.CancelEmailChange(s.ctx), "nothing waits")
		events := func() int {
			return count(t, s.pool, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND data = '{"email_change_canceled": true}'`, s.acme)
		}
		assert.Zero(t, events())
		require.NoError(t, s.ask(email))
		require.Equal(t, email, pendingOf(s.ctx, t, s.svc))
		require.NoError(t, s.svc.CancelEmailChange(s.ctx))
		assert.Empty(t, pendingOf(s.ctx, t, s.svc), kind)
		assert.Equal(t, 1, events())
		if kind == "free" {
			require.ErrorIs(t, s.svc.ConfirmEmailChange(t.Context(), emailChangeToken(t, s.mails, email)), errInvalidToken)
		}
		assert.Equal(t, "bob2@example.com", pendingOf(bob, t, s.svc), "the other organization")
		require.ErrorIs(t, s.svc.CancelEmailChange(t.Context()), apperr.ErrUnauthenticated)
	}
}

// TestCancelEmailChangeDuringLink: a cancel beside a link that is being followed waits for it,
// and then there is nothing to cancel: no event says so.
func TestCancelEmailChangeDuringLink(t *testing.T) {
	s := newTakenStand(t)
	require.NoError(t, s.ask(askedAddresses["free"]))
	err := lockedDuring(t, s.pool, func() error { return s.svc.CancelEmailChange(s.ctx) }, "the link is spent",
		lock("SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE", s.alice),
		lock("UPDATE one_time_token SET used_at = now() WHERE kind = 'email_change' AND user_id = $1 AND used_at IS NULL", s.alice))
	require.NoError(t, err)
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE data ? 'email_change_canceled'"))
}

// TestCancelEmailChangeOfItsOrganization: a session ends the change that its profile shows,
// not one asked for in another organization of the person.
func TestCancelEmailChangeOfItsOrganization(t *testing.T) {
	s := newPasswordStand(t)
	home := principal.With(t.Context(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.bob, s.home)))
	requestEmailChange(s.ctx, t, s.svc, s.mails, nextEmail) // asked in s.org
	require.NoError(t, s.svc.CancelEmailChange(home))
	assert.Equal(t, nextEmail, pendingOf(s.ctx, t, s.svc))
	require.NoError(t, s.svc.CancelEmailChange(s.ctx), "control")
	assert.Empty(t, pendingOf(s.ctx, t, s.svc))
}

// rehearsals counts the letters to nobody.
type rehearsals struct {
	dbtest.Mails
	n int
}

func (q *rehearsals) RehearseTx(context.Context, pgx.Tx, string, string, map[string]string) error {
	q.n++
	return nil
}

// TestResetSameWork: a password reset for nobody does the work of one for an account and
// leaves no link or event (internal/app: nor a letter in the queue of the server).
func TestResetSameWork(t *testing.T) {
	s := newTakenStand(t)
	q := &rehearsals{}
	s.svc.emails = q
	left := func() [2]int {
		return [2]int{count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE kind = 'password_reset'"),
			count(t, s.pool, "SELECT count(*) FROM audit_event WHERE action = 'auth.password_reset_request'")}
	}
	require.NoError(t, s.svc.RequestPasswordReset(t.Context(), "nobody@example.com"))
	assert.Equal(t, 1, q.n)
	assert.Empty(t, q.Sent())
	assert.Equal(t, [2]int{}, left())
	require.NoError(t, s.svc.RequestPasswordReset(t.Context(), "bob@example.com"))
	assert.Equal(t, 1, q.n)
	assert.Equal(t, []string{"bob@example.com"}, q.To("password_reset"))
	assert.Equal(t, [2]int{1, 1}, left())
}
