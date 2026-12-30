package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// supportService is the path of SupportAccessService, and the rest its methods.
const (
	supportService = "/werbot.v1.SupportAccessService/"
	requestAccess  = supportService + "RequestAccess"
	listSupport    = supportService + "ListRequests"
	getSupport     = supportService + "GetRequest"
	approveSupport = supportService + "ApproveRequest"
	denySupport    = supportService + "DenyRequest"
	revokeSupport  = supportService + "RevokeAccess"
	endSupport     = supportService + "EndAccess"
)

// supportRPC is a supportServer with sam, an instance admin and owner of an
// organization of his own, who asks for access to the customer.
type supportRPC struct {
	*supportServer
	home, sam uuid.UUID
	name      string // of sam, as the customer reads it
	samHome   *http.Client
}

func newSupportRPC(t *testing.T, srv *supportServer) *supportRPC {
	t.Helper()
	s := &supportRPC{supportServer: srv}
	s.home = dbtest.Org(t, s.pool)
	s.sam = dbtest.User(t, s.pool, s.home, principal.RoleOwner)
	s.exec(t, "UPDATE users SET instance_admin = true, name = 'Sam', email = login || '@staff.example.test' WHERE id = $1", s.sam)
	s.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", s.sam)
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT name || ' (' || login || ')' FROM users WHERE id = $1", s.sam).Scan(&s.name))
	s.samHome = s.fresh(t, s.home, s.sam)
	return s
}

// fresh is a client of user in org whose second factor passed now.
func (s *supportRPC) fresh(t *testing.T, org, user uuid.UUID) *http.Client {
	t.Helper()
	hc := clientIn(t, s.sys, org, user)
	s.exec(t, "UPDATE user_session SET mfa_at = now() WHERE user_id = $1", user)
	return hc
}

// waiting inserts a pending request of sam to the customer.
func (s *supportRPC) waiting(t *testing.T) uuid.UUID {
	t.Helper()
	return s.insert(t, `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, expires_at)
		SELECT $1, id, $3, email, 'A session does not start', 'admin', '15 minutes', now() + interval '12 hours' FROM users WHERE id = $2`, s.customer.ID, s.sam, s.name)
}

// active is an access of sam to the customer that goes on.
func (s *supportRPC) active(t *testing.T) uuid.UUID {
	t.Helper()
	id := s.waiting(t)
	dbtest.GrantSupport(t, s.pool, id)
	return id
}

func (s *supportRPC) status(t *testing.T, id uuid.UUID) (status string) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT status FROM support_access_request WHERE id = $1", id).Scan(&status))
	return status
}

// told counts the events <verb> of sam about id in the journals of the customer and of
// the installation.
func (s *supportRPC) told(t *testing.T, id uuid.UUID, verb string) (n [2]int) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE org_id = $1 AND action = 'support_access.' || $3),
		count(*) FILTER (WHERE org_id IS NULL AND action = 'instance.support_access.' || $3)
		FROM audit_event WHERE target_id = $2::text AND actor_user_id = $4`, s.customer.ID, id, verb, s.sam).Scan(&n[0], &n[1]))
	return n
}

func byID(id uuid.UUID) string { return `{"id": "` + id.String() + `"}` }

// askFor is the body of RequestAccess to org.
func askFor(org uuid.UUID) string {
	return `{"orgId": "` + org.String() + `", "reason": "A session does not start", "role": "ROLE_MEMBER", "duration": "900s"}`
}

// open is the id of the only pending request of sam to the customer.
func (s *supportRPC) open(t *testing.T) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT id FROM support_access_request WHERE org_id = $1 AND requested_by = $2 AND status = 'pending'",
		s.customer.ID, s.sam).Scan(&id))
	return id
}

// TestRPCRoles: each method serves the people that it is for and nobody else, on a
// built server. What is refused changes neither the customer nor B.
func TestRPCRoles(t *testing.T) {
	s := startSupportRPC(t)
	c := s.customer
	admin, member, ownerB := s.fresh(t, c.ID, c.Admin), s.fresh(t, c.ID, c.Member), s.fresh(t, s.other.ID, s.other.Owner)
	const notInstance, notOwner, denied, missing = "instance admin required", "owner role required", "permission denied", "support request not found"
	refused := func(procedure, body string, who map[*http.Client]string) {
		t.Helper()
		who[http.DefaultClient] = "unauthenticated"
		before, beforeB := s.digest(t, c.ID), s.digest(t, s.other.ID)
		for hc, want := range who {
			code, got := s.ask(t, hc, procedure, body)
			assert.NotEqual(t, http.StatusOK, code, "%s: %s", procedure, want)
			assert.Contains(t, got, want, procedure)
		}
		assert.Equal(t, before, s.digest(t, c.ID), procedure)
		assert.Equal(t, beforeB, s.digest(t, s.other.ID), "%s: B", procedure)
	}

	for _, org := range []uuid.UUID{c.ID, uuid.New()} { // nobody learns which organizations exist
		refused(requestAccess, askFor(org), map[*http.Client]string{s.owner: notInstance, admin: notInstance, member: notInstance, ownerB: notInstance, s.support: supportRefused})
	}
	s.ok(t, s.samHome, requestAccess, askFor(c.ID))
	id := s.open(t)
	assert.Equal(t, [2]int{1, 1}, s.told(t, id, "request"))

	decides := map[*http.Client]string{admin: notOwner, member: notOwner, ownerB: missing, s.samHome: missing, s.support: supportRefused}
	refused(approveSupport, byID(id), decides)
	refused(denySupport, byID(id), decides)
	s.ok(t, s.owner, approveSupport, byID(id))
	assert.Equal(t, "active", s.status(t, id))
	refused(revokeSupport, byID(id), decides)

	refused(listSupport, "{}", map[*http.Client]string{member: denied})
	refused(getSupport, byID(id), map[*http.Client]string{member: missing, ownerB: missing})
	address := "@staff.example.test"
	for _, hc := range []*http.Client{s.owner, admin} {
		for procedure, body := range map[string]string{listSupport: "{}", getSupport: byID(id)} {
			got := s.ok(t, hc, procedure, body)
			assert.Contains(t, got, id.String(), procedure)
			assert.NotContains(t, got, "@", "%s: the customer reads no address", procedure)
		}
	}
	for procedure, body := range map[string]string{listSupport: `{"mine": true}`, getSupport: byID(id)} {
		got := s.ok(t, s.samHome, procedure, body)
		assert.Contains(t, got, address, procedure)
		assert.NotContains(t, got, c.Owner.String(), "%s: who decided is for the customer", procedure)
	}
	assert.NotContains(t, s.ok(t, ownerB, listSupport, "{}"), id.String())
	assert.Contains(t, s.ok(t, s.support, listSupport, "{}"), id.String(), "support reads the requests as every admin")

	// The end is for the person alone, also from the session in the customer's organization.
	refused(endSupport, byID(id), map[*http.Client]string{s.owner: missing, admin: missing, member: missing, ownerB: missing, s.support: missing})
	assert.Equal(t, "active", s.status(t, id))
	s.ok(t, s.owner, revokeSupport, byID(id))
	assert.Equal(t, "revoked", s.status(t, id))
	id = s.active(t)
	inside := clientIn(t, s.sys, c.ID, s.sam)
	refused(endSupport, byID(s.request), map[*http.Client]string{inside: missing})
	s.ok(t, inside, endSupport, byID(id))
	assert.Equal(t, "ended", s.status(t, id))
	code, _ := s.ask(t, inside, listSupport, "{}")
	assert.Equal(t, http.StatusUnauthorized, code, "the session has gone with the access")

	// A pending request stays when the right goes by SQL: the person can take it back.
	id = s.waiting(t)
	s.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", s.sam)
	refused(requestAccess, askFor(c.ID), map[*http.Client]string{s.samHome: notInstance})
	assert.NotContains(t, s.ok(t, s.samHome, getSupport, byID(id)), address)
	s.ok(t, s.samHome, endSupport, byID(id))
	assert.Equal(t, "expired", s.status(t, id))
	assert.Equal(t, [2]int{1, 1}, s.told(t, id, "withdraw"))
	for _, method := range []string{requestAccess, listSupport, getSupport, approveSupport, denySupport, revokeSupport, endSupport} {
		assert.False(t, agentic.AgentProcedures[method], "%s: no agent token", method)
	}
}

// TestRPCFreshMFA: a request and the decisions need a second factor that is fresh; the
// end of the own access does not, and it is in both journals.
func TestRPCFreshMFA(t *testing.T) {
	guarded := freshMFAProcedures()
	for procedure, want := range map[string]bool{requestAccess: true, approveSupport: true, denySupport: true, revokeSupport: true,
		endSupport: false, listSupport: false, getSupport: false} {
		assert.Equal(t, want, guarded[procedure], procedure)
	}
	require.Contains(t, guarded, werbotv1connect.SupportAccessServiceRequestAccessProcedure)

	s := startSupportRPC(t)
	s.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", s.customer.Owner)
	age := func(age string) {
		s.exec(t, "UPDATE user_session SET mfa_at = now() - $1::interval WHERE user_id = ANY($2)", age, []uuid.UUID{s.customer.Owner, s.sam})
	}
	// guards sends the request with an old factor, which changes nothing, and with a fresh one.
	guards := func(hc *http.Client, procedure, body string) {
		t.Helper()
		age("6 minutes")
		before := s.digest(t, s.customer.ID)
		code, got := s.ask(t, hc, procedure, body)
		assert.Equal(t, http.StatusForbidden, code, procedure)
		assert.Contains(t, got, `"mfa required"`, procedure)
		assert.Equal(t, before, s.digest(t, s.customer.ID), procedure)
		age("1 minute")
		s.ok(t, hc, procedure, body)
	}
	guards(s.samHome, requestAccess, askFor(s.customer.ID))
	id := s.open(t)
	guards(s.owner, approveSupport, byID(id))
	guards(s.owner, revokeSupport, byID(id))
	guards(s.owner, denySupport, byID(s.waiting(t)))

	id = s.active(t)
	age("6 minutes")
	s.ok(t, s.samHome, listSupport, `{"mine": true}`)
	s.ok(t, s.samHome, endSupport, byID(id))
	assert.Equal(t, "ended", s.status(t, id))
	assert.Equal(t, [2]int{1, 1}, s.told(t, id, "end"))

	id = s.active(t)
	s.exec(t, "DELETE FROM totp_secret WHERE user_id = $1", s.sam)
	_, got := s.ask(t, s.samHome, requestAccess, askFor(s.customer.ID))
	assert.Contains(t, got, "mfa factor required for support access", "without a factor nothing can be fresh")
	s.exec(t, "UPDATE org_setting SET require_mfa = 'all' WHERE org_id = $1", s.home)
	_, got = s.ask(t, s.samHome, getSupport, byID(id))
	assert.Contains(t, got, "mfa enrollment required", "control")
	s.ok(t, s.samHome, endSupport, byID(id))
	assert.Equal(t, [2]int{1, 1}, s.told(t, id, "end"))
}

// TestRPCValidation: what the API does not take is refused and changes nothing, and a
// correct request passes after it.
func TestRPCValidation(t *testing.T) {
	s := startSupportRPC(t)
	good := askFor(s.customer.ID)
	with := func(field, value string) string {
		require.Contains(t, good, field)
		return strings.Replace(good, field, value, 1)
	}
	before := s.digest(t, s.customer.ID)
	for _, r := range []struct{ request, body string }{
		{requestAccess, with(s.customer.ID.String(), "x")},
		{requestAccess, with("A session does not start", "too short")},
		{requestAccess, with("A session does not start", strings.Repeat("a", 1001))},
		{requestAccess, with("A session does not start", `a line \u202e turned round`)},
		{requestAccess, with(`"role"`, `"ticket": "`+strings.Repeat("1", 257)+`", "role"`)},
		{requestAccess, with("ROLE_MEMBER", "ROLE_OWNER")},
		{requestAccess, with(`"role": "ROLE_MEMBER", `, "")},
		{requestAccess, with("900s", "899s")},
		{requestAccess, with("900s", "14401s")},
		{requestAccess, with(`, "duration": "900s"`, "")},
		{requestAccess, with(`"900s"`, `"3601s", "emergency": true`)},
		{listSupport, `{"status": "approved"}`},
		{getSupport, `{"id": "x"}`},
		{approveSupport, `{"id": "x"}`},
		{denySupport, `{"id": ""}`},
		{revokeSupport, `{}`},
		{endSupport, `{"id": "x"}`},
	} {
		hc := map[bool]*http.Client{true: s.samHome, false: s.owner}[r.request == requestAccess]
		code, got := s.ask(t, hc, r.request, r.body)
		assert.Equal(t, http.StatusBadRequest, code, "%s %s: %s", r.request, r.body, got)
		assert.Contains(t, got, "invalid_argument", "%s %s", r.request, r.body)
	}
	assert.Equal(t, before, s.digest(t, s.customer.ID))
	s.ok(t, s.samHome, requestAccess, good)
	s.ok(t, s.owner, listSupport, `{"status": "pending"}`)
}
