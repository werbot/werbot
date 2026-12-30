//go:build unix

package app

import (
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// The statement that takes the right of an instance admin away from one person, for the
// documentation. The role comes first: without it the login of the server may not change
// the row, and the owner of the tables changes none and is told "UPDATE 0".
const (
	asSystemRole   = "SET LOCAL ROLE werbot_system"
	noMoreInstance = "UPDATE users SET instance_admin = false WHERE lower(email) = lower($1) AND instance_admin"
)

// losing gives sam an access with a shell, runs lose and checks that the access is over
// at once and for good: every way in is shut, the shell ends within terminateWithin, and
// support.expire closes the request once, with reason in the journal of the customer.
func (s *supportE2E) losing(t *testing.T, svc *services, reason string, lose func()) {
	t.Helper()
	s.exec(t, "DELETE FROM rate_limit WHERE key LIKE 'support_request:%'")
	s.samHome = s.fresh(t, s.home, s.sam)
	p := s.granted(t)
	shell := s.ssh(t, s.st.gwSSH)
	live := s.st.liveSession(t, "ssh", s.box)

	lose()
	lost := time.Now() // lose is more than the loss: a whole call, or a job
	s.refused(t, p.hc, whoAmI, "{}", "unauthenticated")
	closedWithin(t, shell.sess.Wait, terminateWithin)
	ended, _ := s.st.sessionEndOf(t, live)
	assert.Less(t, ended.Sub(lost), terminateWithin)
	t.Logf("%s: the session ended after %v", reason, ended.Sub(lost).Round(time.Millisecond))
	assert.False(t, s.st.allowed(t, s.key, s.login+"+box"), "the SSH key")
	back, _ := s.enter(t, s.home)
	assert.Nil(t, back, "a switch")

	expireNow(t, svc)
	require.Eventually(t, func() bool { return s.status(t, p.request) == "ended" }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, 1, s.journal(t, &s.customer.ID, p.request)["support_access.end"])
	assert.Equal(t, 1, countRows(t, s.sys, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'support_access.end' AND target_id = $2
		AND data->>'reason' = $3`, s.customer.ID, p.request.String(), reason), "the reason %s", reason)
}

// asksAgain expects that a new request of sam, who signed in again, is answered with
// why, also an emergency one, and with "" that it is taken, and takes it back.
func (s *supportE2E) asksAgain(t *testing.T, why string) {
	t.Helper()
	hc := s.fresh(t, s.home, s.sam)
	if why != "" {
		s.refused(t, hc, requestAccess, askAdmin(s.customer.ID), why)
		s.refused(t, hc, requestAccess, emergencyTo(s.customer.ID), why)
		return
	}
	s.ok(t, hc, requestAccess, askAdmin(s.customer.ID))
	s.ok(t, hc, endSupport, byID(s.open(t)))
}

// TestE2ESupportOffboarding: what an operator, the own organization or the person does
// when somebody leaves or an account may be in foreign hands ends the running access.
// A person who is disabled in one of two own organizations, or is no instance admin any
// more, gets no new one either; who was only signed out has to sign in again first.
func TestE2ESupportOffboarding(t *testing.T) {
	s := startSupportE2E(t)
	svc, second := s.st.services(t), dbtest.Org(t, s.pool)
	untouched := s.untouched(t, s.other.ID)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", second, s.sam)
	at := func(t *testing.T, org uuid.UUID, fn func(tx pgx.Tx) error) {
		t.Helper()
		require.NoError(t, dbx.InOrg(t.Context(), s.pool, org, uuid.Nil, fn))
	}

	t.Run("disabled in one of two own organizations", func(t *testing.T) {
		s.losing(t, svc, "requester_disabled", func() {
			at(t, second, func(tx pgx.Tx) error {
				return svc.Identity.Deprovision(t.Context(), tx, second, s.sam, identity.ReasonSCIM, "scim:e2e")
			})
		})
		s.asksAgain(t, "no disabled membership in any")
		at(t, second, func(tx pgx.Tx) error { return svc.Identity.Reactivate(t.Context(), tx, second, s.sam, "e2e") })
		s.asksAgain(t, "")
	})
	t.Run("no instance admin", func(t *testing.T) {
		email := s.emailOf(t, s.sam)
		s.losing(t, svc, "requester_not_admin", func() { s.takeInstanceAdmin(t, email) })
		s.asksAgain(t, "instance admin required")
		assert.Equal(t, 1, countRows(t, s.sys, "SELECT count(*) FROM users WHERE instance_admin"), "the owner of the installation stays one")
		s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", s.sam)
		s.asksAgain(t, "")
	})
	t.Run("no instance admin, by another one", func(t *testing.T) {
		events := s.removals(t)
		s.losing(t, svc, "requester_not_admin", func() { s.ok(t, s.owner, removeAdmin, `{"userId": "`+s.sam.String()+`"}`) })
		assert.Equal(t, events+1, s.removals(t))
		s.refused(t, s.samHome, listAdmins, "{}", "instance admin required")
		s.ok(t, s.samHome, whoAmI, "{}") // the work at home goes on
		s.asksAgain(t, "instance admin required")
		s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", s.sam)
		s.asksAgain(t, "")
	})
	t.Run("signed out by the own organization", func(t *testing.T) {
		s.losing(t, svc, "requester_signed_out", func() {
			at(t, s.home, func(tx pgx.Tx) error {
				return svc.Identity.RevokeSessions(t.Context(), tx, s.home, s.sam, identity.ReasonSSF)
			})
		})
		s.refused(t, s.samHome, whoAmI, "{}", "unauthenticated")
		s.asksAgain(t, "")
	})
	t.Run("password reset by the emailed link", func(t *testing.T) {
		email := s.emailOf(t, s.sam)
		s.ok(t, http.DefaultClient, "/werbot.v1.AuthService/RequestPasswordReset", `{"email": "`+email+`"}`)
		link := regexp.MustCompile(regexp.QuoteMeta(s.base+"/reset-password/") + `([\w-]+)`)
		var token string
		require.Eventually(t, func() bool {
			for _, mail := range s.mail.with(s.base + "/reset-password/")[email] {
				token = link.FindStringSubmatch(mail.body)[1]
			}
			return token != ""
		}, 20*time.Second, 20*time.Millisecond)
		s.losing(t, svc, "requester_signed_out", func() {
			s.ok(t, http.DefaultClient, "/werbot.v1.AuthService/ResetPassword", `{"token": "`+token+`", "newPassword": "a new long password"}`)
		})
		s.refused(t, s.samHome, whoAmI, "{}", "unauthenticated")
		s.asksAgain(t, "")
	})
	untouched()
}

func (s *supportE2E) emailOf(t *testing.T, user uuid.UUID) (email string) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", user).Scan(&email))
	return email
}

// takeInstanceAdmin runs the documented statement as the login of the server, after a
// try without the role, which must change nothing.
func (s *supportE2E) takeInstanceAdmin(t *testing.T, email string) {
	t.Helper()
	login := dbtest.LoginPool(t, s.pool)
	_, err := login.Exec(t.Context(), noMoreInstance, email)
	require.ErrorContains(t, err, "permission denied")
	tag, err := dbtest.OwnerPool(t, s.pool).Exec(t.Context(), noMoreInstance, email)
	require.NoError(t, err)
	require.Zero(t, tag.RowsAffected())
	require.NoError(t, pgx.BeginFunc(t.Context(), login, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), asSystemRole); err != nil {
			return err
		}
		tag, err = tx.Exec(t.Context(), noMoreInstance, email)
		return err
	}))
	require.EqualValues(t, 1, tag.RowsAffected())
}
