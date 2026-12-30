package app

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/cli"
)

// TestE2ECLIOrganizations runs login --org, org list and org switch against
// the server: a browser in another organization cannot approve and spends no
// code, and a switch ends the CLI session it replaces.
func TestE2ECLIOrganizations(t *testing.T) {
	s := startStack(t)
	ctx, b := t.Context(), s.browser(t)
	made, err := werbotv1connect.NewOrganizationServiceClient(b.hc, s.url).CreateOrganization(ctx,
		connect.NewRequest(&werbotv1.CreateOrganizationRequest{Name: "Second"}))
	require.NoError(t, err)
	auth := werbotv1connect.NewAuthServiceClient(b.hc, s.url)
	me, err := auth.GetSession(ctx, connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err)
	acme, second := me.Msg.GetOrganization().GetId(), made.Msg.GetOrganization().GetId()
	openInBrowser := func(org string) {
		t.Helper()
		_, err := auth.SwitchOrganization(ctx, connect.NewRequest(&werbotv1.SwitchOrganizationRequest{OrgId: org}))
		require.NoError(t, err)
	}
	getenv := env(map[string]string{"WERBOT_HOME": t.TempDir(), "WERBOT_SERVER": s.url})
	werbot := func(out io.Writer, args ...string) error {
		return cli.Execute(ctx, cli.NewRootCommand(cli.Env{Getenv: getenv, Stdout: out, Stderr: io.Discard, OpenBrowser: b.approveLoopback(t)}), args)
	}
	run := func(args ...string) string {
		t.Helper()
		var out strings.Builder
		require.NoError(t, werbot(&out, args...), args)
		return out.String()
	}
	// live is the organization of alice's only CLI session that has not ended.
	live := func() (org string) {
		t.Helper()
		require.NoError(t, s.sys.QueryRow(ctx, "SELECT string_agg(org_id::text, ',') FROM cli_session WHERE revoked_at IS NULL").Scan(&org))
		return org
	}

	var out syncBuffer
	done := make(chan error, 1)
	go func() { done <- werbot(&out, "login", "--device", "--org", "sECOND") }()
	require.Eventually(t, func() bool { return userCode.MatchString(out.String()) }, settle, 10*time.Millisecond)
	approve := func() error {
		_, err := b.consent.ApproveDeviceCode(ctx, connect.NewRequest(&werbotv1.ApproveDeviceCodeRequest{
			UserCode: userCode.FindStringSubmatch(out.String())[1]}))
		return err
	}
	err = approve()
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "the browser is in Acme")
	require.ErrorContains(t, err, "organization mismatch")
	openInBrowser(second)
	require.NoError(t, approve(), "the refusal left the code usable")
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("device login did not finish within 30s")
	}
	assert.Equal(t, second, live())

	var list struct {
		Organizations []struct {
			Name, Role string
			Current    bool
		}
		Restricted bool
	}
	current := func() (names []string) {
		t.Helper()
		require.NoError(t, json.Unmarshal([]byte(run("org", "list", "--json")), &list))
		require.Len(t, list.Organizations, 2)
		for _, o := range list.Organizations {
			assert.Equal(t, "owner", o.Role)
			if o.Current {
				names = append(names, o.Name)
			}
		}
		return names
	}
	assert.Equal(t, []string{"Second"}, current())
	assert.False(t, list.Restricted)

	assert.Contains(t, run("org", "switch", second), `Already in organization "Second"`)
	require.ErrorContains(t, werbot(io.Discard, "org", "switch", "Third"), "not a member of organization")
	assert.Equal(t, second, live(), "the session goes on")

	openInBrowser(acme)
	assert.Contains(t, run("org", "switch", "acme"), `Switched to organization "Acme"`)
	assert.Equal(t, []string{"Acme"}, current())
	assert.Equal(t, acme, live(), "the old CLI session ended")

	openInBrowser(second)
	assert.Contains(t, run("login", "--org", strings.ToUpper(second)), "as alice; certificate valid until")
	assert.Equal(t, second, live())
}
