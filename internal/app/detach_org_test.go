package app

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestDetachCommand: the operator detaches a child by its id. The answer names both
// organizations and the quotas that are gone, and the running access of the MSP is over. A
// refusal, a wrong id and the command without --yes change nothing, and the child of B stays its child.
func TestDetachCommand(t *testing.T) {
	t.Parallel()
	pool, url := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	child, ofB := dbtest.NewChildTenant(t, pool, a.ID, "child"), dbtest.NewChildTenant(t, pool, b.ID, "of-b")
	dbtest.Unchanged(t, pool, ofB.ID)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	count := func(sql string, args ...any) (n int) {
		t.Helper()
		require.NoError(t, sys.QueryRow(t.Context(), sql, args...).Scan(&n))
		return n
	}
	_, request := dbtest.NewSupport(t, pool, child)
	dbtest.GrantSupport(t, pool, request)
	exec("UPDATE support_access_request SET msp_name = $2 WHERE id = $1", request, a.Name)
	exec(`INSERT INTO org_limit (org_id, "limit", value, set_by) VALUES ($1, 'gateway_pools', 2, 'msp:x'), ($1, 'active_humans', 5, 'msp:x')`, child.ID)
	var out bytes.Buffer
	vars := map[string]string{"WERBOT_DATABASE_URL": url, "WERBOT_PUBLIC_URL": testPublicURL, "WERBOT_SECRET_KEY": testSecretKey, "WERBOT_DATA_DIR": t.TempDir()}
	run := func(args ...string) error {
		out.Reset()
		return cli.Execute(t.Context(), NewRootCommand(cli.Env{Getenv: env(vars), Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard}, Options{}), append([]string{"detach-organization"}, args...))
	}
	children := "SELECT count(*) FROM organization WHERE parent_id IS NOT NULL"

	require.ErrorContains(t, run(), "accepts 1 arg(s)")
	require.ErrorContains(t, run("acme"), "invalid UUID")
	require.ErrorContains(t, run(uuid.NewString()), "organization not found")
	require.ErrorContains(t, run(a.ID.String()), "organization has no parent")
	exec("UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND role = 'owner'", child.ID)
	require.ErrorContains(t, run(child.ID.String()), "organization has no enabled owner: invite one first with werbot-server invite-owner")
	exec("UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1", child.ID)
	require.Equal(t, 2, count(children))
	assert.Zero(t, count("SELECT count(*) FROM audit_event WHERE action LIKE '%.detach'"))

	require.EqualError(t, run(child.ID.String()), fmt.Sprintf("nothing has changed: %q (%s) is a child of %q (%s); run the command again with --yes to detach it", child.Name, child.ID, a.Name, a.ID))
	assert.Empty(t, out.String())
	require.Equal(t, 2, count(children))
	assert.Zero(t, count("SELECT count(*) FROM audit_event WHERE action LIKE '%.detach'"))
	assert.Equal(t, 1, count("SELECT count(*) FROM membership WHERE support_request_id = $1", request))

	require.ErrorContains(t, run("--yes", a.ID.String()), "organization has no parent")
	require.NoError(t, run("--yes", child.ID.String()))
	assert.Equal(t, `"`+child.Name+`" (`+child.ID.String()+`) is no longer a child of "`+a.Name+`" (`+a.ID.String()+").\nQuotas removed: active_humans 5, gateway_pools 2.\n", out.String())
	assert.Equal(t, 1, count(children))
	assert.Equal(t, 3, count("SELECT count(*) FROM audit_event WHERE action LIKE '%.detach'"))
	assert.Equal(t, 1, count("SELECT count(*) FROM support_access_request WHERE id = $1 AND status = 'ended'", request))
	assert.Zero(t, count("SELECT count(*) FROM membership WHERE support_request_id = $1", request))

	require.NoError(t, run("--help"))
	assert.Contains(t, out.String(), "usage report", "what the MSP loses")
}
