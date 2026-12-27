package identity

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// domainStand is limitStand with a provider in A and the ways through which it names a new person.
type domainStand struct {
	*limitStand
	ref    IdPRef
	client func(email string) error // the form
}

// The verified domain of A and of B; every other address is outside both.
const (
	domainA = "a.example.test"
	domainB = "b.example.test"
)

func newDomainStand(t *testing.T) *domainStand {
	t.Helper()
	s := &domainStand{limitStand: newLimitStand(t)}
	verifyDomain(t, s.pool, s.a, domainA)
	verifyDomain(t, s.pool, s.b, domainB)
	s.ref = signupRef(s.pool, s.a, seedProvider(t, s.pool, s.a, "corp", true))
	dir := directory(s.a, s.ref.IdPID)
	dir.password = func(login, _ string) (IdPRef, ExternalIdentity, error) {
		return s.ref, externalIn("dn:"+login, login), nil
	}
	require.NoError(t, s.svc.cfg.Connectors.Add(dir))
	client := newAuthClient(t, s.svc)
	s.client = func(email string) error {
		_, err := loginExternal(client, s.ref.IdPID, email, testPassword)
		return err
	}
	return s
}

// redirect, form and scim are the ways of email into A.
func (s *domainStand) redirect(email string) error {
	_, err := extLogin(s.t, s.svc, s.ref, externalIn("sub-"+email, email))
	return err
}

func (s *domainStand) scim(email string) error {
	_, _, err := provision(s.t, s.svc, s.svc.pool, s.a, ProvisionInput{Email: email})
	return err
}

func (s *domainStand) ways() map[string]func(string) error {
	return map[string]func(string) error{"redirect": s.redirect, "form": s.client, "scim": s.scim}
}

// account is a user of the installation with a proved email, in org unless it is uuid.Nil.
func (s *domainStand) account(org uuid.UUID, login, email string) uuid.UUID {
	s.t.Helper()
	id := seedUser(s.t, s.pool, s.b, login, principal.RoleMember)
	s.exec("UPDATE users SET email = $2, email_verified_at = now() WHERE id = $1", id, email)
	if org != s.b {
		s.exec("DELETE FROM membership WHERE user_id = $1", id)
	}
	if org != s.b && org != uuid.Nil {
		join(s.t, s.pool, org, id, principal.RoleMember)
	}
	return id
}

func (s *domainStand) exec(query string, args ...any) {
	s.t.Helper()
	_, err := s.pool.Exec(s.t.Context(), query, args...)
	require.NoError(s.t, err)
}

// people is every account, membership and link, and every event but the refusals.
func (s *domainStand) people() (out []string) {
	s.t.Helper()
	require.NoError(s.t, s.pool.QueryRow(s.t.Context(), `SELECT array_agg(x ORDER BY x) FROM (SELECT m::text AS x FROM membership m
		UNION ALL SELECT u::text FROM users u UNION ALL SELECT l::text FROM user_idp_link l
		UNION ALL SELECT a::text FROM audit_event a WHERE action <> 'member.create.deny') s`).Scan(&out))
	return out
}

func (s *domainStand) denials(org uuid.UUID) int {
	s.t.Helper()
	return count(s.t, s.pool, "SELECT count(*) FROM audit_event WHERE action = 'member.create.deny' AND org_id = $1", org)
}

// strangers are addresses outside the domain of A, each a different answer to "has it an account?".
func (s *domainStand) strangers() map[string]string {
	disabledIn := s.account(s.b, "disabled", "disabled@out.example.test")
	s.account(s.b, "member", "member@out.example.test")
	s.account(uuid.Nil, "nowhere", "nowhere@out.example.test")
	disable(s.t, s.pool, s.b, disabledIn)
	setInstanceAdmin(s.t, s.pool, s.account(uuid.Nil, "admin", "admin@out.example.test"), true)
	s.account(s.b, "inb", "inb@"+domainB)
	return map[string]string{
		"free": "free@out.example.test", "member elsewhere": "member@out.example.test", "disabled elsewhere": "disabled@out.example.test",
		"without an organization": "nowhere@out.example.test", "instance admin": "admin@out.example.test",
		"domain of B": "free@" + domainB, "domain of B, account": "inb@" + domainB, "subdomain": "free@sub." + domainA,
	}
}

// TestProviderDomain: in the cloud a provider and SCIM bring a new person in only
// under a domain that the organization verified. Every other address gets one refusal,
// whether it has an account or not, and nothing is written but the event of the refusal.
func TestProviderDomain(t *testing.T) {
	s := newDomainStand(t)
	strangers := s.strangers()
	before := s.people()
	for way, enter := range s.ways() {
		for who, email := range strangers {
			err := enter(email)
			want := ErrDomainNotVerified
			if way == "form" {
				assert.Equal(t, apperr.ToConnect(want).Error(), errText(err), "%s, %s", way, who)
				assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "%s, %s", way, who)
				continue
			}
			assert.Equal(t, want, err, "%s, %s", way, who)
		}
	}
	assert.Equal(t, before, s.people(), "nothing is written")
	assert.Zero(t, s.denials(s.b), "nothing in B")

	for way, enter := range s.ways() {
		assert.NoError(t, enter(way+"@"+domainA), "control: %s under the verified domain", way)
	}
	verifyDomain(t, s.pool, s.a, "out.example.test")
	assert.NoError(t, s.redirect("free@out.example.test"), "control: the domain is verified now")
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestProviderDomainFirst: the domain is asked before the plan, the state of the organization
// and the account, which another transaction may hold.
func TestProviderDomainFirst(t *testing.T) {
	s := newDomainStand(t)
	id := s.account(s.b, "member", "member@out.example.test")
	free := held(t, s.pool, accountRow+" FOR UPDATE", id)
	for way, enter := range map[string]func(string) error{"redirect": s.redirect, "scim": s.scim} {
		assert.Equal(t, ErrDomainNotVerified, enter("member@out.example.test"), "%s, a held account", way)
	}
	free()
	s.room(0)
	s.exec("UPDATE organization SET state = 'suspended' WHERE id = $1", s.a)
	for way, enter := range map[string]func(string) error{"redirect": s.redirect, "scim": s.scim} {
		for _, email := range []string{"free@out.example.test", "member@out.example.test"} {
			assert.Equal(t, ErrDomainNotVerified, enter(email), "%s, %s", way, email)
		}
		assert.Error(t, enter("new@"+domainA), "control: the organization takes nobody in")
	}
}

// TestProviderDomainMember: whoever is a member keeps every way with any address: an old
// member, one who accepted an invitation, a disabled one; also when the domain is gone.
func TestProviderDomainMember(t *testing.T) {
	s := newDomainStand(t)
	s.account(s.a, "bob", "bob@out.example.test")
	require.NoError(t, s.accept(invite(s.alice, t, s.svc, s.mails, "ina@gmail.com", principal.RoleMember), "ina"))
	for _, email := range []string{"bob@out.example.test", "ina@gmail.com"} {
		for range 2 { // by the email, then by the link
			require.NoError(t, s.redirect(email), email)
			require.NoError(t, s.scim(email), email)
		}
		id, created, err := provision(t, s.svc, s.svc.pool, s.a, ProvisionInput{Email: email})
		require.NoError(t, err)
		assert.False(t, created)
		assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1 AND email = $2", id, email))
	}

	require.NoError(t, s.redirect("carol@"+domainA), "control")
	s.exec("UPDATE org_domain SET verified_at = NULL WHERE org_id = $1", s.a)
	require.NoError(t, s.redirect("carol@"+domainA), "a member after the domain is gone")
	require.NoError(t, s.scim("carol@"+domainA), "the same through SCIM")
	assert.Equal(t, ErrDomainNotVerified, s.redirect("dave@"+domainA), "a new person")
	assert.Equal(t, ErrDomainNotVerified, s.scim("dave@"+domainA))

	disable(t, s.pool, s.a, userIDByLogin(t, s.pool, "bob"))
	assert.Equal(t, ErrMembershipDisabled, s.redirect("bob@out.example.test"), "a disabled member, as before")
	require.NoError(t, s.scim("bob@out.example.test"))
	s.exec("DELETE FROM membership WHERE org_id = $1 AND user_id = $2", s.a, userIDByLogin(t, s.pool, "bob"))
	assert.Equal(t, ErrDomainNotVerified, s.scim("bob@out.example.test"), "removed: only an invitation brings the person back")
}

// TestProviderDomainRole: the mapping of a provider makes nobody outside the domain an admin,
// who would get the letters to the admins of A, neither with the sign-in nor afterwards.
func TestProviderDomainRole(t *testing.T) {
	s := newDomainStand(t)
	ref, id := s.ref, s.account(s.b, "member", "member@out.example.test")
	ref.Mapping = []ClaimMapping{roleRule(principal.RoleAdmin), {Claim: "groups", Regex: "ops", Role: principal.RoleAdmin}}
	enter := func(email string) error {
		_, err := extLogin(t, s.svc, ref, roleIn(externalIn("sub-"+email, email), principal.RoleAdmin))
		return err
	}
	admins := func() int {
		return count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1 AND role = 'admin'", s.a)
	}
	for _, email := range []string{"free@out.example.test", "member@out.example.test"} {
		assert.Equal(t, ErrDomainNotVerified, enter(email), email)
	}
	require.NoError(t, dbx.InOrg(t.Context(), s.svc.pool, s.a, uuid.Nil, func(tx pgx.Tx) error {
		return s.svc.ApplyRoleMapping(t.Context(), tx, ref, id, []string{"ops"})
	}))
	assert.Zero(t, admins())
	require.NoError(t, enter("new@"+domainA))
	assert.Equal(t, 1, admins(), "control: under the verified domain")
}

// TestProviderDomainRemovedMeanwhile: a member who is removed while SCIM waits for the account is new.
func TestProviderDomainRemovedMeanwhile(t *testing.T) {
	s := newDomainStand(t)
	id := s.account(s.a, "bob", "bob@out.example.test")
	err := lockedDuring(t, s.pool, func() error { return s.scim("bob@out.example.test") }, "",
		lock(accountRow+" FOR UPDATE", id), lock("DELETE FROM membership WHERE user_id = $1", id))
	assert.Equal(t, ErrDomainNotVerified, err)
	assert.False(t, s.isMember(s.a, "bob"))
}

// TestProviderDomainSupport: a temporary member of support access is no member for a provider.
func TestProviderDomainSupport(t *testing.T) {
	s := newSupportStand(t)
	plans := limits.NewPlans(s.svc.logger())
	require.NoError(t, plans.SetSource(&limitStand{t: t}))
	s.svc.cfg.PlanLimits = limits.New(plans)
	s.svc.cfg.PlanLimits.SetCloud(func() bool { return true })
	s.grant(t, s.request)
	ref := signupRef(s.pool, s.customer, seedProvider(t, s.pool, s.customer, "main", true))
	for _, email := range []string{staffEmail, "free@example.com"} {
		_, err := extLogin(t, s.svc, ref, externalIn("sub-"+email, email))
		assert.Equal(t, ErrDomainNotVerified, err, email)
		_, _, err = provision(t, s.svc, s.svc.pool, s.customer, ProvisionInput{Email: email})
		assert.Equal(t, ErrDomainNotVerified, err, email)
	}
}
