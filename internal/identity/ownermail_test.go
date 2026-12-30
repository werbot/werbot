package identity

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const noteTemplate = "test.note"

const (
	aliceAt = "alice@example.com"
	bobAt   = "bob@example.com"
)

// mailStand is a lostStand whose accounts have confirmed their addresses: two owners of Acme
// who sign in through a saml provider only, and B.
type mailStand struct {
	*lostStand
	mails *dbtest.Mails
}

func newMailStand(t *testing.T) *mailStand {
	t.Helper()
	s := &mailStand{lostStand: newLostStand(t)}
	s.mails = s.svc.emails.(*dbtest.Mails)
	s.exec(t, "UPDATE users SET email_verified_at = now()")
	return s
}

// inSystem is what a module does: the plans first, then the call in a transaction of the
// system.
func (s *mailStand) inSystem(t *testing.T, linkOnly bool, lost ...sdk.Feature) (links int, err error) {
	t.Helper()
	if err := s.svc.LearnOwnerPlans(context.Background(), s.org); err != nil {
		return 0, err
	}
	err = dbx.System(context.Background(), s.svc.pool, dbx.ReasonModule, func(tx pgx.Tx) (err error) {
		links, err = s.svc.MailOwners(context.Background(), tx, s.org, noteTemplate, map[string]string{"reason": "free"}, lost, linkOnly)
		return err
	})
	return links, err
}

// send returns the number of links and the url of each letter by its recipient.
func (s *mailStand) send(t *testing.T, linkOnly bool, lost ...sdk.Feature) (int, map[string]string) {
	t.Helper()
	s.mails.Reset()
	links, err := s.inSystem(t, linkOnly, lost...)
	require.NoError(t, err)
	urls := map[string]string{}
	for _, m := range s.mails.Sent() {
		assert.Equal(t, [3]string{noteTemplate, "Acme", "free"}, [3]string{m.Template, m.Data["org"], m.Data["reason"]})
		assert.NotContains(t, urls, m.To, "one letter each")
		urls[m.To] = m.Data["url"]
	}
	return links, urls
}

// written counts the tokens and the events, B included.
func (s *mailStand) written(t *testing.T) [2]int {
	t.Helper()
	return [2]int{count(t, s.pool, "SELECT count(*) FROM one_time_token"), count(t, s.pool, "SELECT count(*) FROM audit_event")}
}

func rawToken(t *testing.T, url string) string {
	t.Helper()
	raw, ok := strings.CutPrefix(url, "https://werbot.test/reset-password/")
	require.True(t, ok, "a link to the reset page")
	require.NotEmpty(t, raw)
	return raw
}

// TestMailOwnersLinkWhenNobodySignsIn: each owner gets a link of 72 hours and the
// organization an event without the link; B gets nothing.
func TestMailOwnersLinkWhenNobodySignsIn(t *testing.T) {
	s := newMailStand(t)
	links, urls := s.send(t, false, sdk.FeatureSAML)
	require.Equal(t, 2, links)
	require.Len(t, urls, 2)
	alice, bob := rawToken(t, urls[aliceAt]), rawToken(t, urls[bobAt])
	assert.NotEqual(t, alice, bob)

	assert.Equal(t, 2, count(t, s.pool, `SELECT count(*) FROM one_time_token WHERE kind = 'password_reset' AND used_at IS NULL
		AND user_id IN ($1, $2) AND org_id IS NULL AND expires_at = created_at + interval '72 hours'`, s.alice, s.bob))
	assert.Equal(t, 2, count(t, s.pool, `SELECT count(*) FROM audit_event WHERE action = 'auth.password_link' AND org_id = $1
		AND actor_kind = 'system' AND actor_user_id IS NULL AND target_type = 'user' AND target_id IN ($2::text, $3::text)
		AND ip IS NULL AND data = '{}'`, s.org, s.alice, s.bob))
	assert.Equal(t, [2]int{2, 2}, s.written(t), "nothing else, nothing of B")
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM audit_event a WHERE strpos(a::text, $1) > 0 OR strpos(a::text, $2) > 0", alice, bob))
}

// TestMailOwnersNoLink: while an owner can sign in without what is lost there is no link,
// and a letter for links only is not sent.
func TestMailOwnersNoLink(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(t *testing.T, s *mailStand)
		lost []sdk.Feature
	}{
		"nothing is lost":       {func(*testing.T, *mailStand) {}, nil},
		"another feature":       {func(*testing.T, *mailStand) {}, []sdk.Feature{sdk.FeatureSCIM}},
		"the verified home":     {func(t *testing.T, s *mailStand) { s.home(t) }, []sdk.Feature{sdk.FeatureSAML}},
		"a provider that stays": {func(t *testing.T, s *mailStand) { seedProvider(t, s.pool, s.org, "second", true) }, []sdk.Feature{sdk.FeatureSAML}},
		"an owner with a password": {func(t *testing.T, s *mailStand) {
			s.exec(t, "UPDATE users SET password_hash = $2 WHERE id = $1", s.bob, testPasswordHash())
		}, []sdk.Feature{sdk.FeatureSAML}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMailStand(t)
			links, _ := s.send(t, true, sdk.FeatureSAML)
			require.Equal(t, 2, links, "control")
			before := s.written(t)
			tc.set(t, s)

			links, urls := s.send(t, false, tc.lost...)
			assert.Zero(t, links)
			assert.Equal(t, map[string]string{aliceAt: "", bobAt: ""}, urls)
			links, urls = s.send(t, true, tc.lost...)
			assert.Zero(t, links)
			assert.Empty(t, urls)
			assert.Equal(t, before, s.written(t))
		})
	}
}

// TestPasswordLinkOneTime: a link sets the password once, within 72 hours, and only the
// newest one.
func TestPasswordLinkOneTime(t *testing.T) {
	s := newMailStand(t)
	ctx := context.Background()
	link := func() string {
		_, urls := s.send(t, true, sdk.FeatureSAML)
		return rawToken(t, urls[aliceAt])
	}
	age := func(by string) { s.exec(t, "UPDATE one_time_token SET expires_at = expires_at - $1::interval", by) }

	first, second := link(), link()
	require.ErrorIs(t, s.svc.ResetPassword(ctx, first, testPassword), apperr.ErrNotFound, "a new send voids the old link")
	age("72 hours")
	require.ErrorIs(t, s.svc.ResetPassword(ctx, second, testPassword), apperr.ErrNotFound, "past 72 hours")
	age("-1 minute")
	require.NoError(t, s.svc.ResetPassword(ctx, second, testPassword), "71 hours 59 minutes after the send")
	res, err := s.svc.Login(ctx, aliceAt, testPassword, "test")
	require.NoError(t, err)
	assert.NotEmpty(t, res.Token)
	require.ErrorIs(t, s.svc.ResetPassword(ctx, second, testPassword), apperr.ErrNotFound, "one use")

	links, urls := s.send(t, false, sdk.FeatureSAML)
	assert.Zero(t, links, "an owner signs in again")
	assert.Equal(t, map[string]string{aliceAt: "", bobAt: ""}, urls)
}

// TestMailOwnersOnlyActiveVerified: letters go to active owners only, links to the confirmed
// addresses of these only.
func TestMailOwnersOnlyActiveVerified(t *testing.T) {
	s := newMailStand(t)
	dana := seedUser(t, s.pool, s.org, "dana", principal.RoleOwner)
	seedUser(t, s.pool, s.org, "adm", principal.RoleAdmin)
	_, request := dbtest.NewSupport(t, s.svc.pool, dbtest.Tenant{ID: s.org, Name: "Acme"})
	dbtest.GrantSupport(t, s.svc.pool, request)
	s.exec(t, "UPDATE users SET password_hash = '', email_verified_at = now() WHERE id = $1", dana)
	s.exec(t, "UPDATE users SET email_verified_at = NULL WHERE id = $1", s.alice)
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", s.bob)

	links, urls := s.send(t, false, sdk.FeatureSAML)
	require.Equal(t, 1, links)
	require.Len(t, urls, 2)
	assert.Empty(t, urls[aliceAt], "an unconfirmed address")
	rawToken(t, urls["dana@example.com"])
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM one_time_token"))
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE user_id = $1", dana))

	links, urls = s.send(t, true, sdk.FeatureSAML)
	assert.Equal(t, 1, links)
	assert.Len(t, urls, 1)
	assert.Contains(t, urls, "dana@example.com")
}

// TestMailOwnersAddressChanges: a change of the address that commits while the letters are
// made leaves no link for the old mailbox.
func TestMailOwnersAddressChanges(t *testing.T) {
	s := newMailStand(t)
	tx, err := s.pool.Begin(context.Background())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(context.Background(), "UPDATE users SET email = 'new@example.com', email_verified_at = NULL WHERE id = $1", s.alice)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := s.inSystem(t, false, sdk.FeatureSAML)
		done <- err
	}()
	endsOrWaits(t, s.svc.pool, done)
	require.NoError(t, tx.Commit(context.Background()))
	require.NoError(t, <-done)

	require.Equal(t, []string{"new@example.com", bobAt}, s.mails.To(noteTemplate))
	assert.Empty(t, s.mails.Of(noteTemplate)[0].Data["url"])
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM one_time_token WHERE user_id = $1", s.alice))
}

// TestMailOwnersBothRoles: it runs in a transaction of the organization, which is werbot_app
// again after it, or of the system; in no other one.
func TestMailOwnersBothRoles(t *testing.T) {
	s := newMailStand(t)
	ctx := context.Background()
	lost := []sdk.Feature{sdk.FeatureSAML}
	undo := errors.New("undo")
	call := func(want string, keep bool) func(pgx.Tx) error {
		return func(tx pgx.Tx) error {
			links, err := s.svc.MailOwners(ctx, tx, s.org, noteTemplate, nil, lost, false)
			require.NoError(t, err)
			assert.Equal(t, 2, links)
			var role string
			require.NoError(t, tx.QueryRow(ctx, "SELECT current_user").Scan(&role))
			assert.Equal(t, want, role)
			if keep {
				return nil
			}
			return undo
		}
	}
	require.ErrorIs(t, dbx.InOrg(ctx, s.svc.pool, s.org, s.joe, call("werbot_app", false)), undo)
	require.ErrorIs(t, dbx.System(ctx, s.svc.pool, dbx.ReasonModule, call("werbot_system", false)), undo)
	assert.Equal(t, [2]int{0, 0}, s.written(t), "a rollback leaves no token and no event")
	require.NoError(t, dbx.InOrg(ctx, s.svc.pool, s.org, s.joe, call("werbot_app", true)))
	require.NoError(t, dbx.System(ctx, s.svc.pool, dbx.ReasonModule, call("werbot_system", true)))

	before := s.written(t)
	s.mails.Reset()
	refused := func(tx pgx.Tx) error {
		_, err := s.svc.MailOwners(ctx, tx, s.org, noteTemplate, nil, lost, false)
		return err
	}
	require.ErrorIs(t, dbx.InOrg(ctx, s.svc.pool, s.b, s.joe, refused), apperr.ErrInvalidArgument, "a transaction of B")
	require.ErrorIs(t, pgx.BeginFunc(ctx, s.svc.pool, refused), apperr.ErrInvalidArgument, "a transaction of no scope")
	assert.Empty(t, s.mails.Sent())
	assert.Equal(t, before, s.written(t))
}
