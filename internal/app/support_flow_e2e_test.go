//go:build unix

package app

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// signedIn is a browser of user, who signed in with a password and has a real second
// factor, and passes it again with fresh.
func (s *supportE2E) signedIn(t *testing.T, user uuid.UUID) (hc *http.Client, fresh func()) {
	t.Helper()
	s.exec(t, "DELETE FROM totp_secret WHERE user_id = $1", user)
	s.exec(t, "UPDATE users SET password_hash = (SELECT password_hash FROM users WHERE login = 'alice') WHERE id = $1", user)
	var email string
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", user).Scan(&email))
	c := login(t, s.base, email)
	return c.hc, s.factor(t, c, user)
}

// factor gives user, who is signed in as c, a TOTP factor, which is not fresh before fresh.
func (s *supportE2E) factor(t *testing.T, c mfaClients, user uuid.UUID) (fresh func()) {
	t.Helper()
	secret := enrollTOTP(t, c)
	s.exec(t, "UPDATE user_session SET mfa_at = now() - interval '6 minutes' WHERE user_id = $1", user)
	return func() { t.Helper(); stepUp(t, c, totpAt(t, secret, 0)) }
}

// owners adds a second owner, and one who is disabled, and returns the address of the first.
func (s *supportE2E) owners(t *testing.T) (second string) {
	t.Helper()
	disabled := dbtest.User(t, s.pool, s.customer.ID, principal.RoleOwner)
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", disabled)
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1",
		dbtest.User(t, s.pool, s.customer.ID, principal.RoleOwner)).Scan(&second))
	return second
}

// mailed waits for the emails about the request id and returns the text of one.
func (s *supportE2E) mailed(t *testing.T, id uuid.UUID, subject string, to ...string) (body string) {
	t.Helper()
	link := s.base + "/settings/support-access?id=" + id.String()
	require.Eventually(t, func() bool { return len(s.mail.with(link)) >= len(to) }, 20*time.Second, 20*time.Millisecond)
	got := s.mail.with(link)
	assert.ElementsMatch(t, to, slices.Collect(maps.Keys(got)), "every enabled owner, and nobody else")
	for address, mails := range got {
		require.Len(t, mails, 1, address)
		assert.Equal(t, subject, mails[0].subject)
		body = mails[0].body
		assert.Contains(t, body, s.name)
		assert.NotContains(t, body, "@staff.example.test", "the address of the person")
	}
	return body
}

// TestE2ESupportAccessFlow: the whole of a support access on a built server with a
// gateway and an email server. sam signs in, passes a second factor and asks; the owners
// get an email; an owner approves; sam switches, reads what support may read, is refused
// what it may not, and works on a resource that a binding opens; sam ends the access.
// Both journals have it all, under a name that stays, and neither B nor the organization
// of sam has changed.
func TestE2ESupportAccessFlow(t *testing.T) {
	s := startSupportE2E(t)
	c := s.customer
	second := s.owners(t)
	sam, samFresh := s.signedIn(t, s.sam)
	ownerFresh := s.factor(t, newMFAClients(s.owner, s.base), c.Owner)
	untouched := s.untouched(t, s.home, s.other.ID)
	ask, toCustomer := askAdmin(c.ID), `{"orgId": "`+c.ID.String()+`"}`

	s.refused(t, sam, requestAccess, ask, "mfa required")
	samFresh()
	s.ok(t, sam, requestAccess, ask)
	id := s.open(t)
	body := s.mailed(t, id, "Support access requested for Acme", "alice@example.com", second)
	assert.Contains(t, body, "Reason: A session does not start")
	assert.Contains(t, body, "Support does not change your settings.")
	s.refused(t, sam, switchOrg, toCustomer, "not_found")
	s.refused(t, s.owner, approveSupport, byID(id), "mfa required")
	ownerFresh()
	s.ok(t, s.owner, approveSupport, byID(id))
	s.ok(t, sam, switchOrg, toCustomer)

	s.reads(t, sam, id)
	s.st.bindSupport(t, supportPerson{user: s.sam, request: id}, s.box)
	require.Eventually(t, func() bool { return s.st.allowed(t, s.key, s.login+"+box") }, settle, 100*time.Millisecond)
	shell := s.ssh(t, s.st.gwSSH)
	live := s.st.liveSession(t, "ssh", s.box)

	s.ok(t, sam, endSupport, byID(id))
	closedWithin(t, shell.sess.Wait, terminateWithin)
	_, reason := s.st.sessionEndOf(t, live)
	assert.Contains(t, []string{"terminated", "access_revoked"}, reason)
	s.nothingLeft(t, sam, id)
	s.journals(t, id, live)
	untouched()
}

// reads checks what sam, an admin by the access id, may read, and three of the methods
// that support never has; the owner reads the commands and changes the setting.
func (s *supportE2E) reads(t *testing.T, sam *http.Client, id uuid.UUID) {
	t.Helper()
	for procedure, shows := range map[string]string{
		"/werbot.v1.MemberService/ListMembers":     s.customer.Admin.String(),
		"/werbot.v1.ResourceService/ListResources": s.box.String(),
		"/werbot.v1.SettingsService/GetSettings":   `"requireMfa"`,
		readSessions:                               `"textHidden":true`, // the commands of alice
		listEvents:                                 "support_access.approve",
		whoAmI:                                     id.String(), // the banner
	} {
		assert.Contains(t, s.ok(t, sam, procedure, "{}"), shows, procedure)
	}
	assert.NotContains(t, s.ok(t, sam, readSessions, "{}"), "echo ok")
	assert.Contains(t, s.ok(t, s.owner, readSessions, "{}"), "echo ok", "control")
	for procedure, body := range map[string]string{
		"/werbot.v1.SettingsService/UpdateSettings":         `{"settings": {"requireMfa": "off"}, "updateMask": "requireMfa"}`,
		"/werbot.v1.SecretStoreService/GetWorkloadIdentity": "{}",
		"/werbot.v1.AccessService/CreateBinding":            `{"subjectType": "user", "subjectId": "` + s.sam.String() + `", "resourceId": "` + s.box.String() + `"}`,
	} {
		s.refused(t, sam, procedure, body, supportRefused)
	}
	s.ok(t, s.owner, "/werbot.v1.SettingsService/UpdateSettings", `{"settings": {"requireMfa": "off"}, "updateMask": "requireMfa"}`)
}

// nothingLeft: after the end of the access id no way of sam into the customer is open.
func (s *supportE2E) nothingLeft(t *testing.T, sam *http.Client, id uuid.UUID) {
	t.Helper()
	code, _ := s.ask(t, sam, whoAmI, "{}")
	assert.Equal(t, http.StatusUnauthorized, code, "the sign-in has gone with the access")
	assert.False(t, s.st.allowed(t, s.key, s.login+"+box"), "the SSH key")
	assert.NotContains(t, s.ok(t, s.samHome, "/werbot.v1.AuthService/ListMyOrganizations", "{}"), s.customer.ID.String())
	back, _ := s.enter(t, s.home)
	assert.Nil(t, back, "a switch")
	assert.Equal(t, "ended", s.status(t, id))
	lines, _ := s.banner(t, s.owner)
	assert.Empty(t, lines)
	assert.Zero(t, countRows(t, s.sys, "SELECT count(*) FROM access_binding WHERE org_id = $1 AND subject_id = $2", s.customer.ID, s.sam), "the binding")
}

// journals: every step of the access id is in the journal of the customer with its mark,
// the ones of sam also in that of the installation; the owner reads the name of sam with
// the login, as in the list of sessions, and sam is no usage of the customer.
func (s *supportE2E) journals(t *testing.T, id, live uuid.UUID) {
	t.Helper()
	var got map[string]int
	require.EventuallyWithT(t, func(ct *assert.CollectT) { // the gateway reports the end of a session and its recording later
		got = s.journal(t, &s.customer.ID, id)
		assert.Equal(ct, got["session.start"], got["session.end"])
		assert.Equal(ct, got["session.start"], got["recording.finish"])
	}, 20*time.Second, 50*time.Millisecond)
	t.Logf("journal of the customer: %v", got)
	assert.Positive(t, got["session.start"])
	for _, once := range []string{"support_access.request", "support_access.approve", "support_access.start", "support_access.end", "auth.login"} {
		assert.Equal(t, 1, got[once], once)
	}
	assert.Equal(t, map[string]int{"instance.support_access.request": 1, "instance.support_access.end": 1}, s.journal(t, nil, id))
	assert.Zero(t, countRows(t, s.sys, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND actor_user_id = $2 AND data->>'support_request_id' IS DISTINCT FROM $3",
		s.customer.ID, s.sam, id.String()), "an event of sam without the mark")

	var events struct {
		Events []struct{ Action, ActorLogin string }
	}
	require.NoError(t, json.Unmarshal([]byte(s.ok(t, s.owner, listEvents, `{"actorUserId": "`+s.sam.String()+`", "pageSize": 200}`)), &events))
	require.NotEmpty(t, events.Events)
	for _, e := range events.Events {
		assert.Equal(t, s.name, e.ActorLogin, e.Action)
	}
	session := s.ok(t, s.owner, "/werbot.v1.SessionService/GetSession", byID(live))
	assert.Contains(t, session, `"userLogin":"`+s.name+`"`)
	assert.Contains(t, session, `"supportRequestId":"`+id.String()+`"`)
	assert.Zero(t, countRows(t, s.sys, "SELECT count(*) FROM usage_daily WHERE org_id = $1 AND subject_id = $2", s.customer.ID, s.sam))
}
