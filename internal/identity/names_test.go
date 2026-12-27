package identity

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestCheckName(t *testing.T) {
	s := &Service{}
	for name, ok := range map[string]string{
		"plain": "Alice", "accent": "Zoë", "combining accent": "Zoe\u0308", "with a non-joiner": "محمد\u200cرضا",
		"emoji with joiners": "\U0001f469\u200d\U0001f4bb", "one letter": "Å", "128 characters": strings.Repeat("я", 128),
		"digits": "42", "spaces inside": "Ana de Armas", "web address on an own installation": "Booking.com",
	} {
		assert.NoError(t, s.checkName("name", ok), name)
	}
	const invisible, length = "name contains invisible characters: invalid argument", "name must be 1 to 128 characters and not blank: invalid argument"
	for name, tc := range map[string]struct{ in, want string }{
		"right to left override": {"a\u202eb", invisible}, "zero width space": {"a\u200bb", invisible}, "only a zero width space": {"\u200b", invisible},
		"line": {"a\nb", invisible}, "zero byte": {"a\x00b", invisible}, "line separator": {"a\u2028b", invisible}, "paragraph separator": {"a\u2029b", invisible},
		"byte order mark": {"\ufeffAlice", invisible}, "soft hyphen": {"Al\u00adice", invisible}, "isolate": {"a\u2066b", invisible},
		"hangul filler": {"\u3164", invisible}, "tag": {"a\U000e0041", invisible},
		"nothing": {"", length}, "129 characters": {strings.Repeat("я", 129), length}, "spaces": {" \u00a0 ", length}, "only joiners": {"\u200d\u200c", length},
	} {
		assert.EqualError(t, s.checkName("name", tc.in), tc.want, name)
	}
}

func TestHasWebAddress(t *testing.T) {
	for _, name := range []string{"evil.com", "Visit evil.com now", "https://x", "HTTP://10.0.0.1/a", "www.evil", "Alice (evil.co.uk)", "a@evil.com", "evil.com/path",
		"EVIL.COM.", "xn--e1afmkfd.xn--p1ai", "пример.рф", "evil\u3002com", "evil\uff0ecom", "evil.\u200dcom", "x.github.io"} {
		assert.True(t, hasWebAddress(name), name)
	}
	for _, name := range []string{"Alice", "J. Smith", "J.R.R. Tolkien", "John Smith Jr.", "Acme Inc.", "Acme S.A.", "Sp. z o.o.", "Müller e.V.", "St.Pauli", "Node.js",
		"Version 1.2.3", "com", "A - B", "...", "U.S. Steel", "Dr.Ahmed", "Ana, de Armas"} {
		assert.False(t, hasWebAddress(name), name)
	}
}

// TestNamesRefusedWhereTyped: every place where a person types a name asks the rule, and a
// refusal writes nothing.
func TestNamesRefusedWhereTyped(t *testing.T) {
	const bad = "Al\u202eice"
	svc, pool, q := newTestService(t)
	in := setupInput("owner@example.com", "owner")
	for _, change := range []func(*SetupInput){func(in *SetupInput) { in.Name = bad }, func(in *SetupInput) { in.OrganizationName = bad }} {
		wrong := in
		change(&wrong)
		_, err := svc.Setup(t.Context(), wrong, "ua")
		require.ErrorIs(t, err, apperr.ErrInvalidArgument)
		require.ErrorIs(t, svc.SetupByOperator(t.Context(), wrong), apperr.ErrInvalidArgument)
	}
	assert.Zero(t, count(t, pool, "SELECT (SELECT count(*) FROM users) + (SELECT count(*) FROM organization)"))
	_, err := svc.Setup(t.Context(), in, "ua")
	require.NoError(t, err, "control: the same form with other names")

	other := seedOrg(t, pool, "Other")
	seedUser(t, pool, other, "olga", principal.RoleOwner)
	owner, _ := loginCtx(t, svc, "owner")
	state := func() [3]int {
		return [3]int{count(t, pool, "SELECT count(*) FROM users"), count(t, pool, "SELECT count(*) FROM organization"), count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1", other)}
	}
	before := state()
	system := func(fn func(pgx.Tx) error) error { return dbx.System(t.Context(), svc.pool, dbx.ReasonInstance, fn) }
	raw := invite(owner, t, svc, q, "bob@example.com", principal.RoleMember)
	for what, try := range map[string]func(name string) error{
		"account": func(name string) error {
			return system(func(tx pgx.Tx) error {
				_, err := svc.CreateUserTx(t.Context(), tx, "carol@example.com", name, testPassword)
				return err
			})
		},
		"organization": func(name string) error {
			return system(func(tx pgx.Tx) error { _, err := svc.CreateOrganization(t.Context(), tx, name, uuid.Nil); return err })
		},
		"invitee": func(name string) error {
			_, err := svc.AcceptInvite(t.Context(), AcceptInput{Token: raw, Login: "bob", Name: name, Password: testPassword}, "ua")
			return err
		},
		"profile": func(name string) error {
			_, err := svc.UpdateProfile(owner, name, "owner@example.com", "")
			return err
		},
	} {
		require.ErrorContains(t, try(bad), "contains invisible characters", what)
		assert.Equal(t, before, state(), what)
		require.NoError(t, try("Alice"), "control: %s", what)
		before = state()
	}
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1", other), "the other organization has its owner alone")
}

// TestNamesWithWebAddress: where organizations have plans, a typed name has no web address.
func TestNamesWithWebAddress(t *testing.T) {
	s := newLimitStand(t)
	verifyDomain(t, s.pool, s.b, "corp.com")
	const bad = "Visit evil.com"
	_, err := s.svc.UpdateProfile(s.alice, bad, "alice@example.com", "")
	require.EqualError(t, err, "name contains a web address: invalid argument")
	create := func() error {
		return dbx.System(t.Context(), s.svc.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
			_, err := s.svc.CreateOrganization(t.Context(), tx, bad, uuid.Nil)
			return err
		})
	}
	require.EqualError(t, create(), "organization name contains a web address: invalid argument")

	person, _, err := provision(t, s.svc, s.pool, s.b, ProvisionInput{Email: "eva@corp.com", Name: bad})
	require.NoError(t, err)
	nameless, _, err := provision(t, s.svc, s.pool, s.b, ProvisionInput{Email: "ann@corp.com"})
	require.NoError(t, err)
	assert.Equal(t, []string{"eva", "ann"}, []string{nameOf(t, s.pool, person), nameOf(t, s.pool, nameless)}, "a directory: the login")

	s.svc.cfg.PlanLimits.SetCloud(nil) // an own installation: a source of plans alone makes no cloud
	require.NoError(t, create())
	_, err = s.svc.UpdateProfile(s.alice, bad, "alice@example.com", "")
	require.NoError(t, err)
}

// TestProviderNames: a name from a provider is never refused: what the rule forbids is
// taken out, and with nothing left the name is the login.
func TestProviderNames(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	seedUser(t, pool, other, "olga", principal.RoleOwner)
	ref := signupRef(pool, org, seedProvider(t, pool, org, "corp", true))
	for i, tc := range []struct{ in, want string }{
		{"A\u202elice\n", "Alice"}, {"محمد\u200cرضا", "محمد\u200cرضا"}, {"\u200b\u2028", ""}, {strings.Repeat("я", 129), ""}, {" Visit evil.com ", "Visit evil.com"},
	} {
		login := string(rune('a'+i)) + "-user"
		id, created, err := provision(t, svc, pool, org, ProvisionInput{Email: login + "@example.com", Name: tc.in})
		require.NoError(t, err)
		require.True(t, created)
		want := tc.want
		if want == "" {
			want = login
		}
		assert.Equal(t, want, nameOf(t, pool, id), "directory: %q", tc.in)

		in := externalIn("sub-"+login, "x"+login+"@example.com")
		in.Name = tc.in
		_, err = extLogin(t, svc, ref, in)
		require.NoError(t, err)
		if tc.want == "" {
			want = "x" + login
		}
		assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM users WHERE email = $1 AND name = $2", in.Email, want), "sign-in: %q", tc.in)
	}
	assert.Equal(t, 1, count(t, pool, "SELECT count(*) FROM membership WHERE org_id = $1", other))
}
