//go:build unix

package app

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// emergencyTo is the body of RequestAccess for an emergency access to org.
func emergencyTo(org uuid.UUID) string {
	return strings.Replace(askFor(org), `"duration"`, `"emergency": true, "duration"`, 1)
}

// replicaWith runs one more server on the database of s, with vars besides the usual.
func (s *stack) replicaWith(t *testing.T, vars map[string]string) (r replica, tunnel string) {
	t.Helper()
	httpAddr, tunnel := freeAddr(t), freeAddr(t)
	all := map[string]string{"WERBOT_DATABASE_URL": s.pool.Config().ConnString(), "WERBOT_HTTP_ADDR": httpAddr, "WERBOT_PUBLIC_URL": "http://" + httpAddr,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": tunnel, "WERBOT_DATA_DIR": t.TempDir(), "WERBOT_ENV": "development"}
	for k, v := range vars {
		all[k] = v
	}
	return startRun(t, []string{"server"}, env(all)).healthy(t), tunnel
}

var possibleAgain = regexp.MustCompile(`possible again at (\S+): `)

// refusedUntil expects that hc gets no emergency access for why, and that the answer
// says it is possible again a day after what of the last request.
func (s *supportE2E) refusedUntil(t *testing.T, hc *http.Client, why, what string) {
	t.Helper()
	before := s.digest(t, s.customer.ID)
	_, got := s.ask(t, hc, requestAccess, emergencyTo(s.customer.ID))
	assert.Contains(t, got, why)
	assert.Equal(t, before, s.digest(t, s.customer.ID), why)
	m := possibleAgain.FindStringSubmatch(got)
	require.NotNil(t, m, got)
	at, err := time.Parse(time.RFC3339, m[1])
	require.NoError(t, err)
	var from time.Time
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT "+what+" FROM support_access_request WHERE org_id = $1 ORDER BY created_at DESC LIMIT 1", s.customer.ID).Scan(&from))
	assert.WithinDuration(t, from.Add(24*time.Hour), at, time.Second)
}

// dayLater moves what has happened about the requests of the customer a day back.
func (s *supportE2E) dayLater(t *testing.T) {
	t.Helper()
	s.exec(t, `UPDATE support_access_request SET decided_at = decided_at - interval '1 day', started_at = started_at - interval '1 day'
		WHERE org_id = $1`, s.customer.ID)
}

// TestE2EEmergencyAccess: an emergency access starts without an owner, and every enabled
// owner gets the email and sees the banner. There is none when the organization does not
// allow it, from a server without an email server, for a day after a denial and for a day
// after the last one started, whoever asks and although an owner revoked it. A refusal
// says until when and changes nothing at the customer.
func TestE2EEmergencyAccess(t *testing.T) {
	s := startSupportE2E(t)
	second, untouched := s.owners(t), s.untouched(t, s.home, s.other.ID)
	org := s.customer.ID
	allow := func(value string) {
		t.Helper()
		s.ok(t, s.owner, "/werbot.v1.SettingsService/UpdateSettings", `{"settings": {"supportEmergencyAccess": "`+value+`"}, "updateMask": "supportEmergencyAccess"}`)
	}
	allow("disabled")
	before := s.digest(t, org)
	s.refused(t, s.samHome, requestAccess, emergencyTo(org), "emergency support access is disabled")
	assert.Equal(t, before, s.digest(t, org))
	allow("allowed")

	noMail, _ := s.st.replicaWith(t, nil)
	before = s.digest(t, org)
	(&lifeServer{base: noMail.api}).refused(t, s.samHome, requestAccess, emergencyTo(org), "email delivery is not configured")
	assert.Equal(t, before, s.digest(t, org))
	noMail.stop() // it would take emails of the queue

	s.ok(t, s.samHome, requestAccess, askFor(org))
	s.ok(t, s.owner, denySupport, byID(s.open(t)))
	s.refusedUntil(t, s.samHome, "support access was denied in the last 24 hours", "decided_at")
	s.dayLater(t)

	s.ok(t, s.samHome, requestAccess, emergencyTo(org))
	lines, _ := s.banner(t, s.owner)
	require.Len(t, lines, 1)
	id := uuid.MustParse(lines[0].RequestID)
	assert.Equal(t, []any{s.name, true}, []any{lines[0].User, lines[0].Emergency})
	hc, answer := s.enter(t, s.home)
	require.NotNil(t, hc, "at once: %s", answer)
	s.ok(t, hc, readSessions, "{}")
	body := s.mailed(t, id, "Emergency support access to Acme started", "alice@example.com", second)
	assert.Contains(t, body, "No owner has approved it.")
	assert.Equal(t, map[string]int{"instance.support_access.emergency": 1}, s.journal(t, nil, id))
	got := s.journal(t, &org, id)
	assert.Equal(t, []int{1, 1, 0}, []int{got["support_access.emergency"], got["support_access.start"], got["support_access.approve"]}, "%v", got)

	kim := s.anotherStaff(t)
	const used = "emergency support access was already used in the last 24 hours"
	s.refusedUntil(t, kim, used, "started_at")
	s.ok(t, s.owner, revokeSupport, byID(id))
	s.refusedUntil(t, kim, used, "started_at")
	s.dayLater(t)
	s.ok(t, kim, requestAccess, emergencyTo(org))
	untouched()
}

// anotherStaff is a browser of another instance admin with an organization of their own.
func (s *supportE2E) anotherStaff(t *testing.T) *http.Client {
	t.Helper()
	home := dbtest.Org(t, s.pool)
	user := dbtest.User(t, s.pool, home, principal.RoleOwner)
	s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", user)
	s.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", user)
	return s.fresh(t, home, user)
}
