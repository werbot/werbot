package identity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// disabledUser seeds login in orgID with role and a membership a SCIM source disabled.
func disabledUser(t *testing.T, pool *pgxpool.Pool, orgID uuid.UUID, login, role string) uuid.UUID {
	t.Helper()
	id := seedUser(t, pool, orgID, login, role)
	_, err := pool.Exec(context.Background(),
		"UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", orgID, id)
	require.NoError(t, err)
	return id
}

func isDisabled(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) bool {
	t.Helper()
	return countRows(t, pool, "SELECT count(*) FROM membership WHERE user_id = $1 AND disabled_at IS NOT NULL", userID) == 1
}

// TestReactivateMemberRPC: owners reactivate anyone, admins anyone but an
// owner, members nobody; the procedure needs a fresh MFA; another
// organization's user is not found.
func TestReactivateMemberRPC(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org, other := seedOrg(t, pool, "acme"), seedOrg(t, pool, "other")
	olga := seedUser(t, pool, org, "olga", principal.RoleOwner)
	seedUser(t, pool, org, "adam", principal.RoleAdmin)
	seedUser(t, pool, org, "mia", principal.RoleMember)
	bob, carl, dave := disabledUser(t, pool, org, "bob", principal.RoleMember),
		disabledUser(t, pool, org, "carl", principal.RoleMember), disabledUser(t, pool, org, "dave", principal.RoleMember)
	oscar, zed := disabledUser(t, pool, org, "oscar", principal.RoleOwner), disabledUser(t, pool, other, "zed", principal.RoleMember)

	h := NewHandler(svc)
	opts := connect.WithInterceptors(RequireFreshMFA(map[string]bool{werbotv1connect.MemberServiceReactivateMemberProcedure: true}))
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewMFAServiceHandler(h, opts))
	mux.Handle(werbotv1connect.NewMemberServiceHandler(h, opts))
	srv := httptest.NewServer(Middleware(svc, nil)(mux))
	t.Cleanup(srv.Close)
	mfa := werbotv1connect.NewMFAServiceClient(srv.Client(), srv.URL)
	members := werbotv1connect.NewMemberServiceClient(srv.Client(), srv.URL)
	reactivate := func(token, id string) error {
		_, err := members.ReactivateMember(context.Background(), cookieReq(&werbotv1.ReactivateMemberRequest{UserId: id}, token))
		return err
	}
	_, ownerToken := loginCtx(t, svc, "olga")
	_, adminToken := loginCtx(t, svc, "adam")
	_, memberToken := loginCtx(t, svc, "mia")

	require.NoError(t, reactivate(ownerToken, bob.String()))
	assert.False(t, isDisabled(t, pool, bob))
	assert.Equal(t, 1, countRows(t, pool, `SELECT count(*) FROM audit_event WHERE action = 'member.reactivate'
		AND actor_kind = 'user' AND actor_user_id = $1 AND target_id = $2 AND data = '{"source": "ui"}'`, olga, bob.String()))

	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(reactivate(memberToken, carl.String())), "member")
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(reactivate(adminToken, oscar.String())), "admin for an owner")
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(reactivate(ownerToken, zed.String())), "another organization")
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(reactivate(ownerToken, "x")))
	assert.True(t, isDisabled(t, pool, carl) && isDisabled(t, pool, oscar) && isDisabled(t, pool, zed))

	require.NoError(t, reactivate(adminToken, carl.String()), "positive control: an admin without a factor")
	enroll(t, mfa, adminToken)
	_, err := pool.Exec(context.Background(), "UPDATE user_session SET mfa_at = now() - interval '6 minutes'")
	require.NoError(t, err)
	assertRefused(t, reactivate(adminToken, dave.String()), "mfa required")
	assert.True(t, isDisabled(t, pool, dave))
}

// TestReactivateMemberRole: the service refuses a member principal by
// itself, whatever handler calls it.
func TestReactivateMemberRole(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	owner, mia := seedUser(t, pool, org, "olga", principal.RoleOwner), seedUser(t, pool, org, "mia", principal.RoleMember)
	bob := disabledUser(t, pool, org, "bob", principal.RoleMember)
	ctx := context.Background()

	err := svc.ReactivateMember(ctx, principal.Principal{UserID: mia, OrgID: org, Role: principal.RoleMember}, bob)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.True(t, isDisabled(t, pool, bob))
	require.NoError(t, svc.ReactivateMember(ctx, principal.Principal{UserID: owner, OrgID: org, Role: principal.RoleOwner}, bob), "positive control")
	assert.False(t, isDisabled(t, pool, bob))
	require.NoError(t, svc.ReactivateMember(ctx, principal.Principal{UserID: owner, OrgID: org, Role: principal.RoleOwner}, bob), "enabled: nothing to do")
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM audit_event WHERE action = 'member.reactivate'"))
}
