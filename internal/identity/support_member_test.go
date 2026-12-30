package identity

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestMemberServiceRefusesSupportMember: nobody changes, removes or enables a
// temporary member: the owner is sent to the revoke, and the identity provider's
// Reactivate gets the same. Disabling is allowed and leaves the sign-ins, which open nothing
// any more, to the end of the access, which then takes the membership as ever. A regular
// member next to it is changed, and disabling one ends the sign-ins at once.
func TestMemberServiceRefusesSupportMember(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	bob := seedUser(t, s.pool, s.customer, "bob", principal.RoleMember)
	h, ctx := NewHandler(s.svc), principal.With(t.Context(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.olga, s.customer)))
	sys := func(fn func(tx pgx.Tx) error) error { return dbx.InOrg(ctx, s.svc.pool, s.customer, s.olga, fn) }
	for _, user := range []uuid.UUID{s.staff, bob} {
		s.exec(t, "INSERT INTO user_session (token_hash, user_id, org_id, expires_at) VALUES (uuid_send(gen_random_uuid()), $1, $2, now() + interval '1 day')", user, s.customer)
	}
	require.NoError(t, sys(func(tx pgx.Tx) error { return s.svc.Deprovision(ctx, tx, s.customer, s.staff, ReasonSCIM, "scim:1") }))
	require.NoError(t, sys(func(tx pgx.Tx) error { return s.svc.Deprovision(ctx, tx, s.customer, bob, ReasonSCIM, "scim:1") }))
	signIns := func(user uuid.UUID) int {
		return count(t, s.pool, "SELECT count(*) FROM user_session WHERE org_id = $1 AND user_id = $2", s.customer, user)
	}
	assert.Equal(t, []int{1, 0}, []int{signIns(s.staff), signIns(bob)})
	calls := map[string]func(user string) error{
		"UpdateMemberRole": func(user string) error {
			_, err := h.UpdateMemberRole(ctx, connect.NewRequest(&werbotv1.UpdateMemberRoleRequest{UserId: user, Role: werbotv1.Role_ROLE_MEMBER}))
			return err
		},
		"UpdateMemberRole, owner": func(user string) error {
			_, err := h.UpdateMemberRole(ctx, connect.NewRequest(&werbotv1.UpdateMemberRoleRequest{UserId: user, Role: werbotv1.Role_ROLE_OWNER}))
			return err
		},
		"ReactivateMember": func(user string) error {
			_, err := h.ReactivateMember(ctx, connect.NewRequest(&werbotv1.ReactivateMemberRequest{UserId: user}))
			return err
		},
		"RemoveMember": func(user string) error {
			_, err := h.RemoveMember(ctx, connect.NewRequest(&werbotv1.RemoveMemberRequest{UserId: user}))
			return err
		},
	}
	for name, call := range calls {
		err := call(s.staff.String())
		assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), name)
		require.ErrorContains(t, err, "support access is ended with revoke, not here", name)
	}
	err := sys(func(tx pgx.Tx) error { return s.svc.Reactivate(ctx, tx, s.customer, s.staff, "scim:1") })
	require.ErrorIs(t, err, errSupportMember)
	assert.Equal(t, 1, count(t, s.pool, `SELECT count(*) FROM membership m JOIN support_access_request r ON r.id = m.support_request_id
		WHERE m.user_id = $1 AND m.role = 'admin' AND m.disabled_at IS NOT NULL AND r.status = 'active'`, s.staff))
	for user, role := range map[uuid.UUID]string{s.staff: principal.RoleMember, bob: principal.RoleAdmin} {
		require.NoError(t, sys(func(tx pgx.Tx) error {
			return dbq.New(tx).UpdateMemberRole(ctx, dbq.UpdateMemberRoleParams{Role: role, OrgID: s.customer, UserID: user})
		}))
	}
	assert.Equal(t, principal.RoleAdmin, memberRole(t, s.pool, s.customer, s.staff), "nor does the statement alone")
	assert.Equal(t, principal.RoleAdmin, memberRole(t, s.pool, s.customer, bob), "control")
	for _, name := range []string{"ReactivateMember", "UpdateMemberRole", "RemoveMember"} {
		require.NoError(t, calls[name](bob.String()), "control: "+name)
	}

	require.NoError(t, s.end(s.request))
	assert.Zero(t, s.members(t))
}

// TestListMembersSupportFields: an owner sees until when a temporary member stays
// and by which request; a regular member has neither.
func TestListMembersSupportFields(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	ctx := principal.With(t.Context(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, s.olga, s.customer)))
	res, err := NewHandler(s.svc).ListMembers(ctx, connect.NewRequest(&werbotv1.ListMembersRequest{}))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetMembers(), 2)
	for _, m := range res.Msg.GetMembers() {
		if m.GetUser().GetId() == s.staff.String() {
			assert.Equal(t, s.request.String(), m.GetSupportRequestId())
			assert.InDelta(t, 3600, m.GetExpiresAt().AsTime().Sub(m.GetJoinedAt().AsTime()).Seconds(), 60)
		} else {
			assert.Empty(t, m.GetSupportRequestId())
			assert.Nil(t, m.GetExpiresAt())
		}
	}
}

// TestSupportMemberNotLinkable: the identity provider of the customer and its SCIM
// get no hold of the account of staff, also with the domain of the address verified
// or a link that is there; its mapping changes no role. Bob, a member with
// the same claims, is linked.
func TestSupportMemberNotLinkable(t *testing.T) {
	s := newSupportStand(t)
	s.grant(t, s.request)
	seedUser(t, s.pool, s.customer, "bob", principal.RoleMember)
	idp := seedProvider(t, s.pool, s.customer, "main", true)
	ref := signupRef(s.pool, s.customer, idp)
	links := func() int { return count(t, s.pool, "SELECT count(*) FROM user_idp_link WHERE user_id = $1", s.staff) }
	closed := func(why string) {
		t.Helper()
		_, err := extLogin(t, s.svc, ref, externalIn("sub-staff", staffEmail))
		require.ErrorIs(t, err, ErrNoAccount, why)
		_, _, err = provision(t, s.svc, s.svc.pool, s.customer, ProvisionInput{Email: staffEmail})
		require.ErrorIs(t, err, apperr.ErrAlreadyExists, why)
		assert.Zero(t, sessionsOf(t, s.pool, s.staff), why)
	}
	closed("the membership is no trust")
	assert.Zero(t, links())
	verifyDomain(t, s.pool, s.customer, "example.com")
	closed("nor with a verified domain")
	assert.Zero(t, links())
	s.expire(t)
	closed("nor expired")
	s.turnBack(t)

	s.exec(t, "INSERT INTO user_idp_link (user_id, idp_id, org_id, subject) VALUES ($1, $2, $3, 'sub-staff')", s.staff, idp, s.customer)
	closed("nor with a link")
	form := formRef(t, s.svc, principal.Principal{OrgID: s.customer, UserID: s.staff})
	var raw string
	require.NoError(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		raw, err = issueToken(t.Context(), newStore(tx), tokenMFALogin, tokenClaims{OrgID: &s.customer, UserID: &s.staff, LoginMethod: form.Kind, IdPID: &form.IdPID})
		return err
	}))
	_, err := s.svc.CompleteMFA(t.Context(), raw, MFAProof{TOTP: codeAt(t, s.secret, currentStep())}, "ua")
	require.ErrorIs(t, err, ErrNoAccount, "nor with a login begun before")
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM audit_event WHERE action = 'auth.mfa.fail'"), "a right factor is no failure")

	require.NoError(t, dbx.InOrg(t.Context(), s.svc.pool, s.customer, s.olga, func(tx pgx.Tx) error {
		r := IdPRef{OrgID: s.customer, IdPID: idp, Mapping: []ClaimMapping{{Claim: "groups", Regex: "never", Role: principal.RoleMember}}}
		if err := s.svc.ApplyRoleMapping(t.Context(), tx, r, s.staff, []string{"staff"}); err != nil {
			return err
		}
		diff, err := s.svc.syncMapping(t.Context(), tx, s.customer, s.staff, r.Mapping, map[string][]string{"groups": {"staff"}})
		assert.Empty(t, diff, "the recheck in the background")
		return err
	}))
	assert.Equal(t, principal.RoleAdmin, memberRole(t, s.pool, s.customer, s.staff))

	_, err = extLogin(t, s.svc, ref, externalIn("sub-bob", "bob@example.com"))
	require.NoError(t, err, "control")
}

// membershipReads is what each query of this package that names the membership does
// about the temporary one of support access: "expiry" asks for expires_at, "regular"
// leaves every temporary member out, and any other text says why neither is needed.
var membershipReads = map[string]string{
	"GetSessionByToken": "expiry", "GetCLISessionRole": "expiry", "LookupCertUser": "expiry", "LookupSSHKeyUser": "expiry",
	"LookupLoginUser": "expiry", "CreateSession": "expiry", "LockLoginMember": "expiry",
	"GetMemberRole": "expiry", "ListUserOrganizations": "expiry", "UserByVerifiedEmail": "expiry", "DisabledMembers": "expiry",
	"LookupUserByID": "expiry", "UserClaims": "expiry",

	"GetLoginUser": "regular", "GetResetUser": "regular", "GetUserOrg": "regular", "GetMemberByEmail": "regular", "FindMemberByEmail": "regular", "SetExternalRole": "regular", "UpdateMemberRole": "regular",
	"IsOrphaned": "regular", "ListOwners": "regular",
	"ListOwnersToMail": "regular", "ListSignInOrgs": "regular", "OwnerHasSession": "regular", "LockUserMemberships": "regular", "LockUserOrgOwners": "regular", "ShareOwnMemberships": "regular",

	"GetEmailTrust":    "column support: a temporary member is never linked",
	"LockMemberRole":   "column support: its callers refuse to change one",
	"ListMembers":      "shows both columns",
	"AddSupportMember": "writes it", "LockSupportMember": "by the request", "DeleteSupportMember": "by the request", "QueueForSupportEnd": "looks for one", "LockTemporaryRole": "a temporary one only", "RecordSignOut": "after lockMember",
	"QueueForChange": "never an owner", "QueueForMemberships": "regular", "QueueForRoles": "regular", "LockExternalRoles": "regular", "NotMembers": "as TeamAndMemberExist",

	"CreateMembership": "a regular one", "JoinOrg": "after GetEmailTrust",
	"LockOrgOwners": "never an owner", "DeleteNonOwnerSessions": "ends sessions",
	"DisableMembership": "allowed", "EnableMembership": "after LockMemberRole",
	"DeleteMembership": "after LockMemberRole", "BeginRemoval": "after LockMemberRole", "LockMemberAlone": "after LockMemberRole",
	"IsSharedAccount": "an account of others stays theirs",
	"GetSessionInfo":  "after the sign-in", "ListOrgMembers": "the snapshot: masks need the teams until the sessions have ended",
	"IsMemberEmail": "no invitation meanwhile", "TeamAndMemberExist": "after the sign-in of a manager",
	"CreateMFAChallenge": "gives nothing: the start of the session asks",
	"HasMembers":         "a temporary one counts too: somebody is in",
}

// TestIdentityMembershipReads: a query that reads the membership has a decision, and
// the text of the query is what it says.
func TestIdentityMembershipReads(t *testing.T) {
	files, err := filepath.Glob("queries/*.sql")
	require.NoError(t, err)
	name, comment := regexp.MustCompile(`^(\w+) :`), regexp.MustCompile(`(?m)^\s*--.*$`)
	seen := 0
	for _, f := range files {
		text, err := os.ReadFile(f) //nolint:gosec // a file of this package
		require.NoError(t, err)
		for _, q := range strings.Split(string(text), "-- name: ")[1:] {
			q = comment.ReplaceAllString(q, "")
			if !strings.Contains(q, "membership") {
				continue
			}
			seen++
			n := name.FindStringSubmatch(q)[1]
			switch membershipReads[n] {
			case "":
				t.Errorf("%s: %s reads the membership without a decision", f, n)
			case "expiry":
				assert.Regexp(t, `expires_at (IS NULL OR (m\.)?expires_at > now\(\)|<= now\(\))`, q, n)
			case "regular":
				assert.Contains(t, q, "support_request_id IS NULL", n)
			}
		}
	}
	assert.Len(t, membershipReads, seen)
}
