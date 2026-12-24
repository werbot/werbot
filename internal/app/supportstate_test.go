package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// instanceOn changes the state of the customer as the instance admin.
func (s *supportServer) instanceOn(t *testing.T, method string) {
	t.Helper()
	s.exec(t, "UPDATE user_session SET mfa_at = now()")
	s.ok(t, s.inB, "/werbot.v1.InstanceService/"+method, `{"orgId": "`+s.customer.ID.String()+`"}`)
}

// enter opens the customer as staff do: a switch from their own organization home. The
// client is nil when the answer is no.
func (s *supportServer) enter(t *testing.T, home uuid.UUID) (hc *http.Client, body string) {
	t.Helper()
	from := clientIn(t, s.sys, home, s.staff)
	s.exec(t, "UPDATE user_session SET mfa_at = now()")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.base+"/werbot.v1.AuthService/SwitchOrganization",
		strings.NewReader(`{"orgId": "`+s.customer.ID.String()+`"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	res, err := from.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	for _, c := range res.Cookies() {
		if c.Name == "werbot_session" && c.Value != "" {
			hc = &http.Client{Transport: headerTransport{"Cookie", "werbot_session=" + c.Value}}
		}
	}
	return hc, res.Status
}

// access is the status of the request of staff and how many temporary memberships it has.
func (s *supportServer) access(t *testing.T) (status string, members int) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT status, (SELECT count(*) FROM membership WHERE support_request_id = r.id) FROM support_access_request r WHERE id = $1",
		s.request).Scan(&status, &members))
	return status, members
}

const (
	readSessions = "/werbot.v1.SessionService/ListSessions"
	whoAmI       = "/werbot.v1.AuthService/GetSession"
)

// TestSuspendDuringSupport: on a built server a suspension signs support out with
// everybody else, and the access stays: they come in again, read and change nothing.
// After the suspension the same sign-in works on.
func TestSuspendDuringSupport(t *testing.T) {
	s := startSupportServer(t)
	home := dbtest.Org(t, s.pool)
	dbtest.User(t, s.pool, home, principal.RoleOwner)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", home, s.staff)
	dbtest.Unchanged(t, s.pool, s.other.ID)
	test := `{"id": "` + s.customer.AuditSink.String() + `"}`
	s.ok(t, s.support, readSessions, "{}")
	_, body := s.ask(t, s.support, testSink, test)
	require.NotContains(t, body, "suspended", "control")

	s.instanceOn(t, "SuspendOrganization")
	for name, hc := range map[string]*http.Client{"support": s.support, "owner": s.owner} {
		code, _ := s.ask(t, hc, whoAmI, "{}")
		assert.Equal(t, http.StatusUnauthorized, code, name)
	}
	status, members := s.access(t)
	assert.Equal(t, []any{"active", 1}, []any{status, members})
	again, answer := s.enter(t, home)
	require.NotNil(t, again, answer)
	s.ok(t, again, readSessions, "{}")
	for _, request := range []string{testSink, "/werbot.v1.AccessRequestService/CreateRequest"} {
		_, body = s.ask(t, again, request, test)
		assert.Contains(t, body, "organization suspended", request)
	}

	s.instanceOn(t, "ResumeOrganization")
	s.ok(t, again, readSessions, "{}")
	_, body = s.ask(t, again, testSink, test)
	assert.NotContains(t, body, "suspended")
}

// TestDeletionDuringSupport: on a built server a deletion by the instance admin, also of
// a suspended organization, ends the access for good: when the organization is active
// again the customer comes back and support does not.
func TestDeletionDuringSupport(t *testing.T) {
	for name, suspended := range map[string]bool{"active": false, "suspended": true} {
		t.Run(name, func(t *testing.T) {
			s := startSupportServer(t)
			home := dbtest.Org(t, s.pool)
			dbtest.User(t, s.pool, home, principal.RoleOwner)
			s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", home, s.staff)
			dbtest.Unchanged(t, s.pool, s.other.ID)
			hc, answer := s.enter(t, home)
			require.NotNil(t, hc, "control: %s", answer)
			s.ok(t, hc, readSessions, "{}")
			if suspended {
				s.instanceOn(t, "SuspendOrganization")
			}

			s.instanceOn(t, "DeleteOrganization")
			gone := func(when string) {
				t.Helper()
				status, members := s.access(t)
				assert.Equal(t, []any{"ended", 0}, []any{status, members}, when)
				code, _ := s.ask(t, hc, whoAmI, "{}")
				assert.Equal(t, http.StatusUnauthorized, code, when)
				back, _ := s.enter(t, home)
				assert.Nil(t, back, when)
			}
			gone("deleted")
			s.instanceOn(t, "ResumeOrganization")
			gone("active again")
			s.ok(t, clientIn(t, s.sys, s.customer.ID, s.customer.Owner), readSessions, "{}")
		})
	}
}
