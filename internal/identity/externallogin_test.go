package identity

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// linkRef is an oidc IdPRef of idpID whose links live in user_idp_link, as
// oidclogin builds it.
func linkRef(pool *pgxpool.Pool, orgID, idpID uuid.UUID, rules ...ClaimMapping) IdPRef {
	return IdPRef{OrgID: orgID, IdPID: idpID, Kind: "oidc", Mapping: rules,
		Lookup: func(ctx context.Context, subject string) (uuid.UUID, bool, error) {
			var id uuid.UUID
			err := pool.QueryRow(ctx, "SELECT user_id FROM user_idp_link WHERE org_id = $1 AND idp_id = $2 AND subject = $3",
				orgID, idpID, subject).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return uuid.Nil, false, nil
			}
			return id, err == nil, err
		},
		Link: func(ctx context.Context, tx pgx.Tx, userID uuid.UUID, subject string) error {
			_, err := tx.Exec(ctx, `INSERT INTO user_idp_link (user_id, idp_id, org_id, subject) VALUES ($1, $2, $3, $4)
				ON CONFLICT (idp_id, subject) DO UPDATE SET last_checked_at = now()`, userID, idpID, orgID, subject)
			return err
		}}
}

func externalIn(sub, email string) ExternalIdentity {
	return ExternalIdentity{Subject: sub, Email: email, Name: "Ext", EmailVerified: true}
}

// roleRule maps the claim "role" to role; roleIn is the identity that claims role.
func roleRule(role string) ClaimMapping { return ClaimMapping{Claim: "role", Regex: role, Role: role} }

func roleIn(in ExternalIdentity, role string) ExternalIdentity {
	in.Claims = map[string][]string{"role": {role}}
	return in
}

// extLogin is ExternalLogin answering the session token.
func extLogin(t *testing.T, svc *Service, ref IdPRef, in ExternalIdentity) (string, error) {
	t.Helper()
	res, err := svc.ExternalLogin(context.Background(), ref, in, "ua")
	return res.Token, err
}

// signupRef is linkRef with allow_signup.
func signupRef(pool *pgxpool.Pool, orgID, idpID uuid.UUID) IdPRef {
	ref := linkRef(pool, orgID, idpID)
	ref.AllowSignup = true
	return ref
}

// linkCall is one call of IdPRef.Link.
type linkCall struct {
	tx      pgx.Tx
	userID  uuid.UUID
	subject string
}

// spyLinks records the Link calls of ref in calls.
func spyLinks(ref IdPRef, calls *[]linkCall) IdPRef {
	link := ref.Link
	ref.Link = func(ctx context.Context, tx pgx.Tx, userID uuid.UUID, subject string) error {
		*calls = append(*calls, linkCall{tx: tx, userID: userID, subject: subject})
		return link(ctx, tx, userID, subject)
	}
	return ref
}

// sessionsOf counts the cookie sessions of userID.
func sessionsOf(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) int {
	t.Helper()
	return countRows(t, pool, "SELECT count(*) FROM user_session WHERE user_id = $1", userID)
}

func loginAudits(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	return countRows(t, pool, "SELECT count(*) FROM audit_event WHERE action = 'auth.login'")
}

func TestExternalLoginLookupFirst(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	seedUser(t, pool, org, "alice", principal.RoleMember)
	idp := seedProvider(t, pool, org, "corp", true)
	_, err := pool.Exec(context.Background(), "INSERT INTO user_idp_link (user_id, idp_id, org_id, subject) VALUES ($1, $2, $3, 'sub-x')", bob, idp, org)
	require.NoError(t, err)

	var calls []linkCall
	token, err := extLogin(t, svc, spyLinks(linkRef(pool, org, idp), &calls), externalIn("sub-x", "alice@example.com"))
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(context.Background(), token)
	require.NoError(t, err)
	assert.Equal(t, bob, p.UserID, "the linked user, not the member with the email")
	require.Len(t, calls, 1)
	assert.NotNil(t, calls[0].tx, "Link runs in the login transaction")
	assert.Equal(t, linkCall{tx: calls[0].tx, userID: bob, subject: "sub-x"}, calls[0])
}

func TestExternalLoginVerifiedEmailLinks(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	idp := seedProvider(t, pool, org, "corp", true)

	var calls []linkCall
	token, err := extLogin(t, svc, spyLinks(linkRef(pool, org, idp), &calls), externalIn("sub-bob", "bob@example.com"))
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(context.Background(), token)
	require.NoError(t, err)
	assert.Equal(t, bob, p.UserID)
	require.Len(t, calls, 1)
	assert.Equal(t, bob, calls[0].userID)
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM user_idp_link WHERE user_id = $1 AND subject = 'sub-bob'", bob))
}

func TestExternalLoginUnverifiedEmailDoesNotLink(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	carol := seedUser(t, pool, org, "carol", principal.RoleMember)
	var calls []linkCall
	ref := spyLinks(IdPRef{OrgID: org, IdPID: uuid.New(), Kind: "saml", AllowSignup: true,
		Lookup: func(context.Context, string) (uuid.UUID, bool, error) { return uuid.Nil, false, nil },
		Link:   func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }}, &calls)

	_, err := extLogin(t, svc, ref, externalIn("sub-carol", "carol@example.com"))
	require.NoError(t, err, "control: a verified email signs carol in")
	require.Len(t, calls, 1)
	require.Equal(t, 1, sessionsOf(t, pool, carol))

	in := externalIn("sub-carol", "carol@example.com")
	in.EmailVerified = false
	_, err = extLogin(t, svc, ref, in)
	require.ErrorIs(t, err, ErrNoAccount)
	assert.Len(t, calls, 1, "Link is not called")
	assert.Equal(t, 1, sessionsOf(t, pool, carol), "no session")
	assert.Equal(t, 1, loginAudits(t, pool), "no audit")
}

func TestExternalLoginSignup(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	idp := seedProvider(t, pool, org, "corp", true)
	ref := linkRef(pool, org, idp, ClaimMapping{Claim: "groups", Regex: "admins", Role: principal.RoleAdmin})
	in := externalIn("sub-carol", "carol@example.com")
	in.Groups = []string{"admins"}

	_, err := extLogin(t, svc, ref, in)
	require.ErrorIs(t, err, ErrNoAccount, "without allow_signup")
	assert.Zero(t, countRows(t, pool, "SELECT count(*) FROM users WHERE email = 'carol@example.com'"))

	ref.AllowSignup = true
	token, err := extLogin(t, svc, ref, in)
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(context.Background(), token)
	require.NoError(t, err)
	assert.Equal(t, principal.RoleAdmin, p.Role, "the role of the mapping")
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM users WHERE id = $1 AND login = 'carol'", p.UserID))
}

func TestExternalLoginLinkErrorRollsBack(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	idp := seedProvider(t, pool, org, "corp", true)
	ops, old := seedTeam(t, pool, org, "ops"), seedTeam(t, pool, org, "old", bob)
	ref := signupRef(pool, org, idp)
	ref.Mapping = []ClaimMapping{{Claim: "groups", Regex: "ops", TeamID: &ops}, {Claim: "groups", Regex: "old", TeamID: &old},
		{Claim: "groups", Regex: "ops", Role: principal.RoleAdmin}}
	dave := externalIn("sub-dave", "dave@example.com")
	dave.Groups = []string{"ops"}
	_, err := extLogin(t, svc, ref, dave)
	require.NoError(t, err, "control: the same login with a working Link")
	require.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM team_member WHERE team_id = $1", ops))

	boom := errors.New("link failed")
	ref.Link = func(context.Context, pgx.Tx, uuid.UUID, string) error { return boom }
	for _, in := range []ExternalIdentity{externalIn("sub-bob", "bob@example.com"), externalIn("sub-carol", "carol@example.com")} {
		in.Groups = []string{"ops"} // the mapping would move bob from old to ops and make him admin
		_, err = extLogin(t, svc, ref, in)
		assert.ErrorIs(t, err, boom, in.Subject)
	}
	assert.Zero(t, countRows(t, pool, "SELECT count(*) FROM users WHERE email = 'carol@example.com'"), "no new user")
	teams, err := svc.UserTeams(context.Background(), org, bob)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{old}, teams, "teams unchanged")
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM membership WHERE user_id = $1 AND role = 'member'", bob), "role unchanged")
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM user_session"), "no session")
	assert.Equal(t, 1, loginAudits(t, pool), "no audit")
}

// A verified identity without an email neither links nor signs up.
func TestExternalLoginVerifiedEmptyEmailIsNoAccount(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	idp := seedProvider(t, pool, org, "corp", true)
	ref := signupRef(pool, org, idp)
	_, err := extLogin(t, svc, ref, externalIn("sub-erin", "erin@example.com"))
	require.NoError(t, err, "control: a verified email signs up")
	users := countRows(t, pool, "SELECT count(*) FROM users")

	_, err = extLogin(t, svc, ref, externalIn("sub-anon", ""))
	require.ErrorIs(t, err, ErrNoAccount)
	assert.Equal(t, users, countRows(t, pool, "SELECT count(*) FROM users"), "no new user")
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM user_idp_link"), "no link")
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM user_session"), "no session")
	assert.Equal(t, 1, loginAudits(t, pool), "no audit")
}

// A user already linked to another subject of the IdP gets no session.
func TestExternalLoginLinkConflictIsNoAccount(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	idp := seedProvider(t, pool, org, "corp", true)
	ref := signupRef(pool, org, idp)
	_, err := extLogin(t, svc, ref, externalIn("sub-1", "bob@example.com"))
	require.NoError(t, err, "control: the first subject links bob")
	users := countRows(t, pool, "SELECT count(*) FROM users")

	_, err = extLogin(t, svc, ref, externalIn("sub-2", "bob@example.com"))
	require.ErrorIs(t, err, ErrNoAccount)
	assert.Equal(t, 1, sessionsOf(t, pool, bob), "no session")
	assert.Equal(t, 1, loginAudits(t, pool), "no audit")
	assert.Equal(t, users, countRows(t, pool, "SELECT count(*) FROM users"), "no new user")
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM user_idp_link WHERE user_id = $1 AND subject = 'sub-1'", bob))
}

func TestExternalLoginAuditMethodIsKind(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	seedUser(t, pool, org, "bob", principal.RoleMember)
	idp := uuid.New()
	ref := IdPRef{OrgID: org, IdPID: idp, Kind: "saml",
		Lookup: func(context.Context, string) (uuid.UUID, bool, error) { return uuid.Nil, false, nil },
		Link:   func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }}

	_, err := extLogin(t, svc, ref, externalIn("sub-bob", "bob@example.com"))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"idp_id": idp.String(), "method": "saml"}, lastLoginData(t, pool))
}

func TestExternalLoginOwnerRoleUnchanged(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	seedUser(t, pool, org, "adam", principal.RoleAdmin)
	seedUser(t, pool, org, "olga", principal.RoleOwner)
	idp := seedProvider(t, pool, org, "corp", true)
	ref := linkRef(pool, org, idp, ClaimMapping{Claim: "groups", Regex: "staff", Role: principal.RoleMember})
	in := externalIn("sub-adam", "adam@example.com")
	in.Groups = []string{"staff"}

	token, err := extLogin(t, svc, ref, in)
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(context.Background(), token)
	require.NoError(t, err)
	require.Equal(t, principal.RoleMember, p.Role, "control: the rule changes an admin")

	in.Subject, in.Email = "sub-olga", "olga@example.com"
	token, err = extLogin(t, svc, ref, in)
	require.NoError(t, err)
	p, err = svc.AuthenticateSession(context.Background(), token)
	require.NoError(t, err)
	assert.Equal(t, principal.RoleOwner, p.Role, "owner is never changed")
	assert.Equal(t, map[string]any{"idp_id": idp.String(), "method": "oidc"}, lastLoginData(t, pool), "no role change audited")
}
