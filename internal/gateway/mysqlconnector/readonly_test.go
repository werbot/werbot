package mysqlconnector

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// hash is a MariaDB password hash in a SHOW GRANTS line; tests check it
// never reaches a finding.
const hash = "*AB12CD34"

func TestCheckGrants(t *testing.T) {
	const to = " TO `ro`@`%`"
	cases := []struct {
		lines []string
		want  []string
	}{
		{[]string{"GRANT USAGE ON *.*" + to, "GRANT SELECT, SHOW VIEW ON `app`.*" + to}, nil},
		{[]string{"GRANT SELECT (`a`, `b`) ON `app`.`t`" + to}, nil},
		{[]string{"GRANT SELECT, INSERT ON `app`.*" + to}, []string{"INSERT ON `app`.*"}},
		{[]string{"GRANT ALL PRIVILEGES ON *.*" + to}, []string{"ALL PRIVILEGES ON *.*"}},
		{[]string{"GRANT SELECT ON `app`.*" + to + " WITH GRANT OPTION"}, []string{"GRANT OPTION ON `app`.*"}},
		{[]string{"GRANT `writer`@`%`" + to}, []string{"role grants are not supported: `writer`@`%`"}},
		{[]string{"GRANT `writer`" + to}, []string{"role grants are not supported: `writer`"}},
		{[]string{"GRANT PROXY ON ``@``" + to}, []string{"PROXY ON ``@``"}},
		{[]string{"GRANT BACKUP_ADMIN ON *.*" + to}, []string{"BACKUP_ADMIN ON *.*"}},
		{[]string{"GRANT APPLICATION_PASSWORD_ADMIN,AUDIT_ADMIN ON *.*" + to},
			[]string{"APPLICATION_PASSWORD_ADMIN ON *.*", "AUDIT_ADMIN ON *.*"}},
		{[]string{"GRANT SELECT (`a`, `b`), INSERT (`c`) ON `app`.`t`" + to}, []string{"INSERT ON `app`.`t`"}},
		{[]string{"GRANT EXECUTE ON PROCEDURE `app`.`p`" + to}, []string{"EXECUTE ON PROCEDURE `app`.`p`"}},
		// names holding " ON " and " TO " inside quotes
		{[]string{"GRANT SELECT ON `a TO b`.`x ON y`" + to}, nil},
		{[]string{"GRANT INSERT ON `a TO b`.*" + to}, []string{"INSERT ON `a TO b`.*"}},
		{[]string{"GRANT `r ON x`@`%`" + to}, []string{"role grants are not supported: `r ON x`@`%`"}},
		// MariaDB: the account's tail is never parsed into a finding
		{[]string{"GRANT USAGE ON *.*" + to + " IDENTIFIED BY PASSWORD '" + hash + "'"}, nil},
		{[]string{"GRANT DELETE ON *.*" + to + " IDENTIFIED BY PASSWORD '" + hash + "' WITH GRANT OPTION"},
			[]string{"DELETE ON *.*", "GRANT OPTION ON *.*"}},
		// quotes of the tail that do not pair never hide a grant option
		{[]string{"GRANT SELECT ON `app`.*" + to + " IDENTIFIED VIA pam USING 'a\\'b' WITH GRANT OPTION"},
			[]string{"GRANT OPTION ON `app`.*"}},
		{[]string{"GRANT SELECT ON `app`.* TO 'o'brien'@'%' WITH GRANT OPTION"}, []string{"GRANT OPTION ON `app`.*"}},
		// privileges or object with a quote or parenthesis left open
		{[]string{"GRANT SELECT (`a`, INSERT ON `app`.`t`" + to}, []string{"unrecognized grant line"}},
		{[]string{"GRANT SELECT), INSERT ON `app`.*" + to}, []string{"unrecognized grant line"}},
		{[]string{"GRANT SELECT)(, INSERT ON `app`.*" + to}, []string{"unrecognized grant line"}},
		{[]string{"GRANT SELECT ON `app.*" + to}, []string{"unrecognized grant line"}},
		{[]string{"GRANT SELECT ON \"app.*" + to}, []string{"unrecognized grant line"}},
		// lines that are not GRANT … TO …
		{[]string{"REVOKE INSERT ON `mysql`.* FROM `ro`@`%`"}, []string{"unrecognized grant line"}},
		{[]string{"SET DEFAULT ROLE `r`@`%` FOR `ro`@`%`"}, []string{"unrecognized grant line"}},
		{[]string{"GRANT SELECT ON `app`.*"}, []string{"unrecognized grant line"}},
		{[]string{"grant select on `app`.*" + to}, []string{"unrecognized grant line"}},
		{[]string{""}, []string{"unrecognized grant line"}},
		// findings in line order
		{[]string{"GRANT UPDATE ON `b`.*" + to, "GRANT USAGE ON *.*" + to, "GRANT INSERT ON `a`.*" + to},
			[]string{"UPDATE ON `b`.*", "INSERT ON `a`.*"}},
	}
	for _, c := range cases {
		got := checkGrants(c.lines)
		require.Equal(t, c.want, got, c.lines)
		for _, f := range got {
			if strings.Contains(f, hash) || strings.Contains(f, "`ro`@") {
				t.Fatal("a finding holds the account tail of a grant line")
			}
		}
	}
}

func TestSplitPrivs(t *testing.T) {
	require.Equal(t, []string{"SELECT", "INSERT", "SHOW VIEW"}, splitPrivs("SELECT (`a,b`, `c`), INSERT(`d`) ,SHOW VIEW"))
	require.Equal(t, []string{""}, splitPrivs(""))
}

// roDB is a fake database of the agent account ro/marker; lines, when not
// nil, answer SHOW GRANTS.
func roDB(t *testing.T, o mysqltest.Options, lines ...string) *mysqltest.DB {
	o.User, o.Password = "ro", marker
	if lines != nil {
		if o.Results == nil {
			o.Results = map[string]*mysql.Result{}
		}
		o.Results["SHOW GRANTS"] = mysqltest.Column("Grants for ro@%", lines...)
	}
	return mysqltest.Start(t, o)
}

// roResource is a resource of db with user app and agent_username ro.
func roResource(t *testing.T, db *mysqltest.DB) gateway.Resource {
	cfg := configOf(t, db)
	cfg.AgentUsername = "ro"
	return gateway.Resource{Name: "mysql-test", Config: marshal(t, cfg)}
}

func agentSecret(pw string) gateway.Secret {
	return gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(pw)}
}

func checkRO(t *testing.T, db *mysqltest.DB) (string, string) {
	return Connector{}.CheckReadonly(t.Context(), roResource(t, db), gateway.Secret{}, agentSecret(marker), tcpDial)
}

func TestCheckReadonly(t *testing.T) {
	db := roDB(t, mysqltest.Options{}, "GRANT USAGE ON *.* TO `ro`@`%`", "GRANT SELECT, SHOW VIEW ON `app`.* TO `ro`@`%`")
	status, detail := checkRO(t, db)
	require.Equal(t, gateway.ReadonlyOK, status)
	require.Empty(t, detail)
	logins := db.Logins()
	require.Len(t, logins, 1)
	require.Equal(t, "ro", logins[0].User, "the check logs in as agent_username, never as username")
	require.True(t, logins[0].OK)
	require.Equal(t, []string{"SHOW GRANTS", "SELECT @@GLOBAL.mandatory_roles"}, db.Queries()[:2])

	status, detail = checkRO(t, roDB(t, mysqltest.Options{}, "GRANT SELECT, INSERT ON `app`.* TO `ro`@`%`"))
	require.Equal(t, gateway.ReadonlyHasWrite, status)
	require.Equal(t, "INSERT ON `app`.*", detail)

	privs := make([]string, 40)
	for i := range privs {
		privs[i] = "INSERT"
	}
	status, detail = checkRO(t, roDB(t, mysqltest.Options{}, "GRANT "+strings.Join(privs, ", ")+" ON `app`.* TO `ro`@`%`"))
	require.Equal(t, gateway.ReadonlyHasWrite, status)
	require.Len(t, strings.Split(detail, "; "), gateway.MaxReadonlyFindings)
	require.LessOrEqual(t, len(detail), 512)

	status, detail = checkRO(t, roDB(t, mysqltest.Options{}, "GRANT DELETE ON *.* TO `ro`@`%` IDENTIFIED BY PASSWORD '"+hash+"'"))
	require.Equal(t, gateway.ReadonlyHasWrite, status)
	if strings.Contains(detail, hash) {
		t.Fatal("the detail holds a password hash")
	}
}

func TestCheckReadonlyErrors(t *testing.T) {
	failed := map[string]*mysql.MyError{"SHOW GRANTS": {Code: 1142, State: "42000", Message: "denied"}}
	for name, db := range map[string]*mysqltest.DB{
		"query error":   roDB(t, mysqltest.Options{Errors: failed}),
		"no result set": roDB(t, mysqltest.Options{}),
		"no grants":     roDB(t, mysqltest.Options{}, []string{}...),
	} {
		status, _ := checkRO(t, db)
		require.Equal(t, gateway.ReadonlyError, status, name)
	}

	db := roDB(t, mysqltest.Options{}, "GRANT USAGE ON *.* TO `ro`@`%`")
	const wrong = "wrong-agent-password-5d2f"
	status, detail := Connector{}.CheckReadonly(t.Context(), roResource(t, db), gateway.Secret{}, agentSecret(wrong), tcpDial)
	require.Equal(t, gateway.ReadonlyError, status)
	if strings.Contains(detail, wrong) || strings.Contains(detail, marker) {
		t.Fatal("the detail holds a credential")
	}

	cfg := configOf(t, db) // no agent_username
	conns := db.Conns()
	status, detail = Connector{}.CheckReadonly(t.Context(), gateway.Resource{Config: marshal(t, cfg)}, gateway.Secret{}, agentSecret(marker), tcpDial)
	require.Equal(t, gateway.ReadonlyError, status)
	require.Equal(t, errNoAgentUsername.Error(), detail)
	require.Equal(t, conns, db.Conns(), "no login without agent_username")

	panicky := func(context.Context, string, string) (net.Conn, error) { panic("malformed") }
	status, detail = Connector{}.CheckReadonly(t.Context(), roResource(t, db), gateway.Secret{}, agentSecret(marker), panicky)
	require.Equal(t, gateway.ReadonlyError, status)
	require.Equal(t, errLoginPanic.Error(), detail)
}

func TestReadonlyMandatoryRoles(t *testing.T) {
	const q = "SELECT @@GLOBAL.mandatory_roles"
	grant := "GRANT SELECT ON `app`.* TO `ro`@`%`"
	cases := []struct {
		name   string
		o      mysqltest.Options
		status string
		detail string
	}{
		{"roles", mysqltest.Options{Results: map[string]*mysql.Result{q: mysqltest.Column(q, "`r`@`%`")}},
			gateway.ReadonlyHasWrite, "mandatory roles are not supported"},
		{"empty", mysqltest.Options{Results: map[string]*mysql.Result{q: mysqltest.Column(q, "")}}, gateway.ReadonlyOK, ""},
		{"mariadb", mysqltest.Options{Errors: map[string]*mysql.MyError{q: {Code: mysql.ER_UNKNOWN_SYSTEM_VARIABLE, State: "HY000", Message: "unknown"}}},
			gateway.ReadonlyOK, ""},
		{"other error", mysqltest.Options{Errors: map[string]*mysql.MyError{q: {Code: 1227, State: "42000", Message: "denied"}}},
			gateway.ReadonlyError, "denied"},
	}
	for _, c := range cases {
		status, detail := checkRO(t, roDB(t, c.o, grant))
		require.Equal(t, c.status, status, c.name)
		require.Contains(t, detail, c.detail, c.name)
	}

	o := mysqltest.Options{Results: map[string]*mysql.Result{q: mysqltest.Column(q, "`r`@`%`")}}
	status, detail := checkRO(t, roDB(t, o, "GRANT INSERT ON `app`.* TO `ro`@`%`"))
	require.Equal(t, gateway.ReadonlyHasWrite, status)
	require.Equal(t, "INSERT ON `app`.*; mandatory roles are not supported", detail)
}
