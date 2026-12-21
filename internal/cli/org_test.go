package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
)

// orgHarness gives the profile of the harness the organization "Acme" (owner)
// next to "Beta" (member) and "Gamma" (admin).
func orgHarness(t *testing.T) (*harness, *loginFake) {
	t.Helper()
	h := newHarness(t)
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	h.orgs = &werbotv1.ListMyOrganizationsResponse{Organizations: []*werbotv1.MyOrganization{
		{Id: p.OrgID.String(), Name: "Acme", Role: werbotv1.Role_ROLE_OWNER, State: "active"},
		{Id: uuid.NewString(), Name: "Beta", Role: werbotv1.Role_ROLE_MEMBER, State: "active"},
		{Id: uuid.NewString(), Name: "Gamma", Role: werbotv1.Role_ROLE_ADMIN, State: "active"},
	}}
	h.session.Store(&werbotv1.GetSessionResponse{ // a login that names no listed organization opens the current one
		User: &werbotv1.User{Id: p.UserID.String(), Login: "alice"}, Organization: &werbotv1.Organization{Id: p.OrgID.String(), Name: "Acme"},
	})
	return h, newLoginFake(t, h)
}

func TestLoginOrgFlag(t *testing.T) {
	h, f := orgHarness(t)
	require.NoError(t, h.run("login", "--org", "beta"))
	assert.Equal(t, "beta", f.hint(t))

	n := f.authorized()
	require.NoError(t, h.run("login"))
	assert.NotContains(t, f.queries[n], "werbot_org", "no --org: no parameter")

	n = f.authorized()
	err := h.run("login", "--org", strings.Repeat("a", 129))
	require.Error(t, err)
	assert.Equal(t, n, f.authorized(), "a hint over 128 bytes is refused before a request")
	err = h.run("login", "--org", "a\x1bb")
	require.Error(t, err)
	assert.Equal(t, n, f.authorized(), "a control character is refused before a request")
}

func TestOrgList(t *testing.T) {
	h, _ := orgHarness(t)
	require.NoError(t, h.run("org", "list"))
	lines := strings.Split(strings.TrimRight(h.out.String(), "\n"), "\n")
	require.Len(t, lines, 4)
	assert.Regexp(t, `^\s+ID\s+NAME\s+ROLE$`, lines[0])
	assert.Regexp(t, `^\*\s+`+h.orgs.Organizations[0].Id+`\s+Acme\s+owner$`, lines[1], "the current organization is marked")
	assert.Regexp(t, `^\s+`+h.orgs.Organizations[1].Id+`\s+Beta\s+member$`, lines[2])
	assert.Regexp(t, `^\s+`+h.orgs.Organizations[2].Id+`\s+Gamma\s+admin$`, lines[3])
	assert.Empty(t, h.errOut.String())
}

func TestOrgListJSON(t *testing.T) {
	h, _ := orgHarness(t)
	require.NoError(t, h.run("org", "list", "--json"))
	var got struct {
		Organizations []struct {
			ID, Name, Role, State string
			Current               bool
		} `json:"organizations"`
		Restricted bool `json:"restricted"`
	}
	require.NoError(t, json.Unmarshal(h.out.Bytes(), &got))
	require.Len(t, got.Organizations, 3)
	assert.Equal(t, "Acme", got.Organizations[0].Name)
	assert.Equal(t, "owner", got.Organizations[0].Role)
	assert.True(t, got.Organizations[0].Current)
	assert.False(t, got.Organizations[1].Current)
	assert.False(t, got.Restricted)
}

// A restricted session lists its organization and explains on stderr; stdout stays a clean table or document.
func TestOrgListRestricted(t *testing.T) {
	h, _ := orgHarness(t)
	h.orgs.Organizations = h.orgs.Organizations[:1]
	h.orgs.Restricted = true
	require.NoError(t, h.run("org", "list"))
	assert.Len(t, strings.Split(strings.TrimSpace(h.out.String()), "\n"), 2)
	assert.Contains(t, h.errOut.String(), "restricted")
	assert.Contains(t, h.errOut.String(), "werbot login --org")
	assert.NotContains(t, h.out.String(), "restricted")

	h.out.Reset()
	require.NoError(t, h.run("org", "list", "--json"))
	assert.JSONEq(t, `{"organizations":[{"id":"`+h.orgs.Organizations[0].Id+`","name":"Acme","role":"owner","state":"active","current":true}],"restricted":true}`, h.out.String())
}

func TestOrgListNeedsLogin(t *testing.T) {
	h, _ := orgHarness(t)
	h.unauth = true
	assert.ErrorIs(t, h.run("org", "list"), clientauth.ErrLoginRequired)
	h.logout(t)
	assert.ErrorIs(t, h.run("org", "list"), clientauth.ErrNotLoggedIn)
}

func TestOrgSwitch(t *testing.T) {
	for name, arg := range map[string]func(*harness) string{
		"by id":               func(h *harness) string { return h.orgs.Organizations[1].Id },
		"by id in upper case": func(h *harness) string { return strings.ToUpper(h.orgs.Organizations[1].Id) },
		"by name":             func(*harness) string { return "Beta" },
		"by name in any case": func(*harness) string { return "bETa" },
	} {
		t.Run(name, func(t *testing.T) {
			h, f := orgHarness(t)
			old, err := clientauth.Current(h.home, h.env.Getenv)
			require.NoError(t, err)
			target := h.orgs.Organizations[1]

			require.NoError(t, h.run("org", "switch", arg(h)))
			assert.Equal(t, target.Id, f.hint(t), "the login asks for the id, whatever was typed")
			assert.Equal(t, []string{old.RefreshToken}, f.revoked, "the previous refresh token is revoked")
			p, err := clientauth.Current(h.home, h.env.Getenv)
			require.NoError(t, err)
			assert.Equal(t, target.Id, p.OrgID.String(), "the profile is the one of the new organization")
			assert.Equal(t, "refresh-new", p.RefreshToken)
			assert.Contains(t, h.out.String(), `Switched to organization "Beta"`)
			assert.Equal(t, 1, h.issued, "the old certificate is gone, the new session has its own")
			assert.FileExists(t, h.dir+"/id_ed25519-cert.pub")
		})
	}
}

func TestOrgSwitchRefusals(t *testing.T) {
	foreign := uuid.NewString()
	for name, tc := range map[string]struct {
		extra func(*harness)
		arg   string
		want  string
		hint  bool // the message also says to run werbot login --org
	}{
		"unknown name":       {arg: "Nowhere", want: `not a member of organization "Nowhere"`},
		"foreign id":         {arg: foreign, want: `not a member of organization "` + foreign + `"`},
		"name that is an id": {arg: "ignored", want: "not a member of organization", extra: func(h *harness) { h.orgs.Organizations[1].Name = foreign }},
		"ambiguous": {
			arg: "beta", want: `organization name "beta" is ambiguous, use the id`,
			extra: func(h *harness) { h.orgs.Organizations[2].Name = "BETA" },
		},
		"restricted": {
			arg: "Beta", want: `not a member of organization "Beta"`, hint: true,
			extra: func(h *harness) {
				h.orgs.Organizations, h.orgs.Restricted = h.orgs.Organizations[:1], true
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := orgHarness(t)
			// Positive control: the same command with a member organization signs in.
			require.NoError(t, h.run("org", "switch", "Gamma"))
			n := f.authorized()
			before, err := clientauth.Current(h.home, h.env.Getenv)
			require.NoError(t, err)

			if tc.extra != nil {
				tc.extra(h)
			}
			arg := tc.arg
			if name == "name that is an id" {
				arg = foreign
			}
			err = h.run("org", "switch", arg)
			require.Error(t, err)
			msg := err.Error()
			assert.Contains(t, msg, tc.want)
			assert.Equal(t, n, f.authorized(), "no browser login started")
			after, err := clientauth.Current(h.home, h.env.Getenv)
			require.NoError(t, err)
			assert.Equal(t, before.RefreshToken, after.RefreshToken, "the profile is untouched")
			assert.Equal(t, tc.hint, strings.Contains(msg, "werbot login --org"), "only a restricted session is told to run werbot login --org")
		})
	}
}

func TestOrgSwitchCurrent(t *testing.T) {
	h, f := orgHarness(t)
	for _, arg := range []string{"Acme", "acme", h.orgs.Organizations[0].Id} {
		require.NoError(t, h.run("org", "switch", arg))
	}
	assert.Zero(t, f.authorized(), "nothing to do: no login")
	assert.Empty(t, f.revoked)
	assert.Contains(t, h.out.String(), `Already in organization "Acme"`)
}

// A login that fails or is refused leaves the old profile and its refresh token usable.
func TestOrgSwitchFailureKeepsProfile(t *testing.T) {
	h, f := orgHarness(t)
	f.deny = true
	old, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)

	require.Error(t, h.run("org", "switch", "Beta"))
	assert.Equal(t, 1, f.authorized(), "the browser was asked")
	assert.Empty(t, f.revoked)
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	assert.Equal(t, old.RefreshToken, p.RefreshToken)
	assert.Equal(t, old.OrgID, p.OrgID)
	assert.FileExists(t, h.dir+"/id_ed25519-cert.pub")
	require.NoError(t, h.run("status"), "the old session still works")
}

// A switch whose certificate fails says that the switch is done, and werbot
// status, which it names, gets the certificate.
func TestOrgSwitchWithoutCertificate(t *testing.T) {
	h, _ := orgHarness(t)
	h.certFail = true
	err := h.run("org", "switch", "Beta")
	require.ErrorContains(t, err, "the switch is done, but there is no ssh certificate yet; run werbot status to get one: ")
	assert.Contains(t, h.out.String(), `Switched to organization "Beta"`)
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	assert.Equal(t, h.orgs.Organizations[1].Id, p.OrgID.String())
	assert.NoFileExists(t, h.dir+"/id_ed25519-cert.pub")

	h.certFail = false
	require.NoError(t, h.run("org", "switch", "Beta"))
	assert.NoFileExists(t, h.dir+"/id_ed25519-cert.pub", "a second switch does not help")
	require.NoError(t, h.run("status"))
	assert.FileExists(t, h.dir+"/id_ed25519-cert.pub")
}

func TestOrgRefusesAgentProfile(t *testing.T) {
	h, f := orgHarness(t)
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	p.Agent = "ops"
	require.NoError(t, p.Save(h.home))
	assert.ErrorIs(t, h.run("org", "list"), clientauth.ErrAgentProfile)
	assert.ErrorIs(t, h.run("org", "switch", "Beta"), clientauth.ErrAgentProfile)
	assert.Zero(t, f.authorized())
}

func TestOrgSwitchDevice(t *testing.T) {
	h, f := orgHarness(t)
	target := h.orgs.Organizations[1]
	require.NoError(t, h.run("org", "switch", "Beta", "--device"))
	assert.Zero(t, f.authorized(), "no browser flow")
	require.Len(t, f.devices, 1, "the device endpoint was called")
	assert.Equal(t, target.Id, f.devices[0].Get("werbot_org"))
	assert.Contains(t, h.out.String(), "BCDF-GHJK")
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	assert.Equal(t, target.Id, p.OrgID.String())

	require.NoError(t, h.run("org", "switch", "Acme"))
	assert.Equal(t, 1, f.authorized(), "without --device the browser flow runs")
	assert.Len(t, f.devices, 1)
}

// A name the server holds for someone else cannot add a row or reach the terminal; JSON keeps it exact.
func TestOrgListPrintsNamesSafely(t *testing.T) {
	h, _ := orgHarness(t)
	evil := "Evil\n*\t" + h.orgs.Organizations[0].Id + "\x1b[31m\u202e\u200f"
	h.orgs.Organizations[1].Name = evil
	require.NoError(t, h.run("org", "list"))
	lines := strings.Split(strings.TrimRight(h.out.String(), "\n"), "\n")
	require.Len(t, lines, 4, "one row per organization")
	assert.Equal(t, 1, strings.Count(h.out.String(), "*"+strings.Repeat(" ", 2)), "only the real current row is marked")
	for _, bad := range []string{"\x1b", "\u202e", "\u200f", "\t"} {
		assert.NotContains(t, h.out.String(), bad)
	}
	assert.Contains(t, lines[2], "Evil?*?")

	h.out.Reset()
	require.NoError(t, h.run("org", "list", "--json"))
	var got struct {
		Organizations []struct{ Name string } `json:"organizations"`
	}
	require.NoError(t, json.Unmarshal(h.out.Bytes(), &got))
	assert.Equal(t, evil, got.Organizations[1].Name)
}

func TestPrintable(t *testing.T) {
	assert.Equal(t, "Acme Corp é 日本", printable("Acme Corp é 日本"))
	assert.Equal(t, "a?b?c?d?e?", printable("a\nb\tc\x1bd\u202ee\u200f"))
}
