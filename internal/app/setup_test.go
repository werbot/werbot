package app

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const operatorPassword = "horse staple battery"

// TestSetupCommand: the operator sets up an installation that has organizations but no
// account; with an account the command is refused. The password comes from standard
// input only and is in no output, error or event.
func TestSetupCommand(t *testing.T) {
	t.Parallel()
	pool, url := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	dbtest.Org(t, pool)
	_, err := sys.Exec(t.Context(), "UPDATE installation SET setup_at = now()")
	require.NoError(t, err)

	run := func(stdin string, args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		e := cli.Env{Getenv: env(map[string]string{"WERBOT_DATABASE_URL": url, "WERBOT_PUBLIC_URL": testPublicURL, "WERBOT_SECRET_KEY": testSecretKey}),
			Stdin: strings.NewReader(stdin), Stdout: &out, Stderr: &out}
		err := cli.Execute(t.Context(), NewRootCommand(e, Options{}), append([]string{"setup"}, args...))
		if err != nil {
			out.WriteString(err.Error())
		}
		for _, password := range []string{operatorPassword, "short-one"} {
			assert.NotContains(t, out.String(), password)
		}
		return out.String(), err
	}
	with := func(email string) []string {
		return []string{"--email", email, "--login", "olga", "--name", "Olga", "--organization", "Acme"}
	}
	for name, tc := range map[string]struct {
		stdin string
		args  []string
		want  string
	}{
		"no organization":         {operatorPassword, with("olga@example.com")[:6], `"organization" not set`},
		"not an email":            {operatorPassword, with("olga"), "email"},
		"short password":          {"short-one", with("olga@example.com"), "password"},
		"no password":             {"", with("olga@example.com"), "password"},
		"password as a flag":      {"", append(with("olga@example.com"), "--password", operatorPassword), "the password is read from"},
		"password as a short one": {"", append(with("olga@example.com"), "-"+operatorPassword), "the password is read from"},
		"password as an argument": {"", append(with("olga@example.com"), operatorPassword), "the password is read from"},
	} {
		out, err := run(tc.stdin, tc.args...)
		require.Error(t, err, name)
		assert.Contains(t, out, tc.want, name)
	}
	accounts := func() (n int) {
		require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM users").Scan(&n))
		return n
	}
	require.Zero(t, accounts())

	out, err := run(operatorPassword+"\r\n", with("olga@example.com")...)
	require.NoError(t, err)
	assert.Equal(t, `olga@example.com is the instance admin and the owner of "Acme". Sign in at `+testPublicURL+"/login.\n", out)
	rows, _ := sys.Query(t.Context(), "SELECT action || data::text FROM audit_event")
	events, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Contains(t, events[0], "instance.setup")
	assert.NotContains(t, events[0], operatorPassword)

	svc := identity.New(pool, nil, identity.Config{WebURL: testPublicURL})
	_, err = svc.Login(t.Context(), "olga@example.com", operatorPassword, "test")
	require.NoError(t, err, "the password is the line without its end")

	_, err = run(operatorPassword, with("eve@example.com")...)
	require.ErrorContains(t, err, "the installation has an account")
	assert.Equal(t, 1, accounts())
	bound, stopped := recordedMarks(t, sys)
	assert.Empty(t, bound+stopped, "only a server records where it runs")
}
