package app

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// listingConnector is an orgConnector that also lists its provider in a transaction.
type listingConnector struct{ *orgConnector }

func (c listingConnector) ListProviders(ctx context.Context, _ pgx.Tx, orgID uuid.UUID) ([]sdk.IdPInfo, error) {
	return c.List(ctx, orgID)
}

// TestInviteOwnerCommand: the operator invites an owner to an organization of which no
// owner can sign in; the emails wait for the server. The license decides whether a provider
// of a module counts, as in the server.
func TestInviteOwnerCommand(t *testing.T) {
	t.Parallel()
	pool, url := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	fx, other := dbtest.Seed(t, pool), dbtest.Seed(t, pool)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	var out bytes.Buffer
	vars := map[string]string{"WERBOT_DATABASE_URL": url, "WERBOT_PUBLIC_URL": testPublicURL, "WERBOT_SECRET_KEY": testSecretKey, "WERBOT_SMTP_HOST": "127.0.0.1", "WERBOT_SMTP_FROM": "werbot@example.test", "WERBOT_DATA_DIR": t.TempDir()}
	e, opts := cli.Env{Getenv: env(vars), Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out}, Options{LicenseKeys: testLicenseKeys}
	run := func(args ...string) error {
		out.Reset()
		return cli.Execute(t.Context(), NewRootCommand(e, opts), append([]string{"invite-owner"}, args...))
	}
	invite := func(org uuid.UUID, email string) error {
		return run("--organization", org.String(), "--email", email)
	}
	queued := func() (n int) {
		t.Helper()
		require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM river_job WHERE kind = 'send_email'").Scan(&n))
		return n
	}

	require.ErrorContains(t, run("--email", "nina@example.com"), `"organization" not set`)
	require.ErrorContains(t, run("--organization", "acme", "--email", "nina@example.com"), "--organization")
	require.ErrorContains(t, invite(fx.OrgID, "nina"), "email")
	require.ErrorContains(t, invite(fx.OrgID, "nina@example.com"), "an owner of the organization can sign in", "a password")
	exec("UPDATE users SET password_hash = '' WHERE id = $1", fx.OwnerID)

	conn := &orgConnector{idps: map[uuid.UUID]uuid.UUID{fx.OrgID: uuid.New()}}
	module := sdk.Module{Name: "idp", Features: []sdk.Feature{conn.Feature()}, Init: func(_ context.Context, h sdk.Host) error {
		h.AddAuthConnector(listingConnector{conn})
		return nil
	}}
	storeLicense(t, pool, []string{string(conn.Feature())}, time.Now().AddDate(1, 0, 0))
	// its form is on the login page for the emails of a verified domain
	exec("INSERT INTO org_domain (org_id, domain, token, verified_at) SELECT $1, split_part(email, '@', 2), repeat('x', 43), now() FROM users WHERE id = $2", fx.OrgID, fx.OwnerID)
	_, err := inviteOwner(t.Context(), e, opts, []sdk.Module{module}, fx.OrgID, "nina@example.com")
	require.ErrorContains(t, err, "an owner of the organization can sign in", "the provider of the module")
	require.Zero(t, queued(), "no refusal sends anything")

	exec("DELETE FROM license")
	done, err := inviteOwner(t.Context(), e, opts, []sdk.Module{module}, fx.OrgID, "nina@example.com")
	require.NoError(t, err, "without the license it signs nobody in")
	assert.Equal(t, "no_sign_in", done.Reason)
	assert.Equal(t, 2, queued(), "the invitation and the owner")

	plans := newPlanSource()
	plans.set(fx.OrgID, sdk.Plan{State: sdk.PlanFrozen})
	opts.OrgPlans = plans
	require.NoError(t, invite(fx.OrgID, "olaf@example.com"), "again, with the command and a frozen plan")
	assert.Contains(t, out.String(), "olaf@example.com is invited to own ")
	assert.Contains(t, out.String(), "(no_sign_in)")
	assert.NotContains(t, out.String(), "/invite/", "the link goes to the invited person only")
	assert.NotContains(t, out.String(), "WERBOT_OUTBOUND")
	vars["WERBOT_OUTBOUND"] = "off"
	require.NoError(t, invite(fx.OrgID, "piet@example.com"))
	assert.Contains(t, out.String(), "The emails wait: WERBOT_OUTBOUND is off: ")
	assert.Contains(t, out.String(), "until the installation is confirmed and the server starts without it.\nTo confirm it: "+confirmCommand)
	bound, stopped := recordedMarks(t, sys)
	assert.Empty(t, bound+stopped, "only a server records where it runs")
	vars["WERBOT_OUTBOUND"] = "on"
	confirmFor(t, sys, "copy.example.test")
	require.NoError(t, invite(fx.OrgID, "rosa@example.com"))
	assert.Contains(t, out.String(), "The emails wait: "+notConfirmed+".\nTo confirm it: "+confirmCommand)
	assert.NotContains(t, out.String(), "WERBOT_OUTBOUND")
	confirmFor(t, sys, "localhost:8080")
	require.NoError(t, invite(fx.OrgID, "sven@example.com"))
	assert.NotContains(t, out.String(), "The emails wait", "confirmed")
	var events, foreign int
	require.NoError(t, sys.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE org_id = $1), count(*) FILTER (WHERE org_id = $2)
		FROM audit_event WHERE action = 'member.invite'`, fx.OrgID, other.OrgID).Scan(&events, &foreign))
	assert.Equal(t, [2]int{5, 0}, [2]int{events, foreign})
}
