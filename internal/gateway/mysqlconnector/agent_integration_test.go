package mysqlconnector

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// agentStand serves agent sessions (agent_username werbot_ro, the stand's
// agent limits) on d's database app; pdp decides their operations.
func agentStand(t *testing.T, d standDB, pdp gateway.PDP) *gwServer {
	t.Helper()
	cfg := d.config(t, "werbot")
	cfg.AgentUsername = "werbot_ro"
	lim := &gateway.AgentLimits{MaxRows: 1000, MaxResultBytes: 1 << 20, StatementTimeout: 30 * time.Second, MaxQueries: 1000}
	return listenGW(t, cfg, passwordSecret(standPassword), gateway.SessionHooks{PDP: pdp, Limits: lim})
}

// checkStand is CheckReadonly of d's resource with agent_username user.
func checkStand(t *testing.T, d standDB, user string) (status, detail string) {
	t.Helper()
	cfg := d.config(t, "werbot")
	cfg.AgentUsername = user
	r := gateway.Resource{Name: "mysql-stand", Type: "mysql", Config: marshal(t, cfg)}
	return Connector{}.CheckReadonly(t.Context(), r, gateway.Secret{}, passwordSecret(standPassword), tcpDial)
}

func TestAgentReadonlyChecks(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		status, detail := checkStand(t, d, "werbot_ro")
		require.Equal(t, [2]string{gateway.ReadonlyOK, ""}, [2]string{status, detail})
		status, detail = checkStand(t, d, "werbot_rw")
		require.Equal(t, [2]string{gateway.ReadonlyHasWrite, "INSERT ON `app`.*"}, [2]string{status, detail})
		status, detail = checkStand(t, d, "werbot_role")
		require.Equal(t, gateway.ReadonlyHasWrite, status)
		require.Contains(t, detail, "role grants are not supported: `werbot_writer`")
		if strings.Contains(detail, "IDENTIFIED") || strings.Contains(detail, "PASSWORD") {
			t.Fatal("what follows TO (MariaDB's password hash) reached the detail")
		}
		if d.maria { // GRANT USAGE … IDENTIFIED VIA mysql_native_password USING '<hash>' OR unix_socket
			status, detail = checkStand(t, d, "werbot_via")
			require.Equal(t, [2]string{gateway.ReadonlyOK, ""}, [2]string{status, detail})
		}

		// SHOW GRANTS quotes names with " under ANSI_QUOTES
		for user, want := range map[string][]string{"werbot_ro": nil, "werbot_rw": {`INSERT ON "app".*`}} {
			c := d.direct(t, user, standPassword)
			_, err := c.Execute("SET SESSION sql_mode = 'ANSI_QUOTES'")
			require.NoError(t, err)
			findings, err := readonlyCheck(t.Context(), c)
			require.NoError(t, err)
			require.Equal(t, want, findings, user)
		}
	})
}

func TestAgentSessionReadOnly(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		c, err := agentStand(t, d, &connectortest.PDP{}).connect(t)
		require.NoError(t, err)
		require.Equal(t, "werbot_ro@%", value(t, c, "SELECT CURRENT_USER()"))
		require.Equal(t, "1", value(t, c, "SELECT @@transaction_read_only"))
		if d.maria {
			require.Equal(t, "30", value(t, c, "SELECT @@max_statement_time"), "seconds")
		} else {
			require.Equal(t, "30000", value(t, c, "SELECT @@max_execution_time"), "milliseconds")
		}
	})
}

// lyingDialect classifies every text as a read.
type lyingDialect struct{}

func (lyingDialect) Classify(string, sqlclass.Options) sqlclass.Result {
	return sqlclass.Result{Classes: []shellclass.Class{shellclass.Read}, Statements: 1}
}

func TestAgentWriteBlockedByGrantsWhenClassifierLies(t *testing.T) {
	old := sqlDialect
	sqlDialect = lyingDialect{}
	t.Cleanup(func() { sqlDialect = old })
	eachStand(t, func(t *testing.T, d standDB) {
		c, err := agentStand(t, d, &connectortest.PDP{}).connect(t)
		require.NoError(t, err)
		_, err = c.Execute("INSERT INTO t VALUES (50, 'agent')")
		me := unwrapMy(t, err)
		require.Equal(t, uint16(mysql.ER_TABLEACCESS_DENIED_ERROR), me.Code, "the database refuses the agent account's write: %s", me.Message)
		require.Equal(t, "3", value(t, d.direct(t, "werbot", standPassword), "SELECT count(*) FROM t"), "the table is unchanged")
	})
}

// denyOpaque is an agent baseline in small: opaque operations are denied.
func denyOpaque(r gateway.AccessRequest) gateway.Decision {
	if slices.Contains(r.Classes, "opaque") {
		return gateway.Decision{Reasons: []string{"baseline"}}
	}
	return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
}

// TestMySQLNoBackslashEscapesSession: a session that lexes texts with
// NO_BACKSLASH_ESCAPES, from the server's global sql_mode or its own SET,
// classifies every operation opaque: an agent is refused, a person with
// query rules gets opaque (Ruling G1).
func TestMySQLNoBackslashEscapesSession(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		person := &connectortest.PDP{}
		g := listenGW(t, d.config(t, "werbot"), passwordSecret(standPassword), gateway.SessionHooks{PDP: person})
		c, err := g.connect(t)
		require.NoError(t, err)
		require.Equal(t, "1", value(t, c, "SELECT 1"))
		require.Equal(t, []string{"read"}, person.Last(t).Classes)
		_, err = c.Execute("SET SESSION sql_mode = 'NO_BACKSLASH_ESCAPES'")
		require.NoError(t, err)
		require.Equal(t, "1", value(t, c, "SELECT 1"))
		require.Equal(t, []string{"opaque"}, person.Last(t).Classes, "the session's own SET")

		root := d.root(t)
		mode := value(t, root, "SELECT @@GLOBAL.sql_mode")
		_, err = root.Execute("SET GLOBAL sql_mode = 'NO_BACKSLASH_ESCAPES'")
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = d.root(t).Execute("SET GLOBAL sql_mode = '" + mode + "'") })
		c, err = agentStand(t, d, &connectortest.PDP{Rule: denyOpaque}).connect(t)
		require.NoError(t, err)
		_, err = c.Execute("SELECT 1")
		me := unwrapMy(t, err)
		require.Equal(t, uint16(mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR), me.Code)
		require.True(t, strings.HasPrefix(me.Message, "werbot: query denied: "), me.Message)
		c, err = g.connect(t)
		require.NoError(t, err)
		require.Equal(t, "1", value(t, c, "SELECT 1"))
		require.Equal(t, []string{"opaque"}, person.Last(t).Classes, "the server's global mode")
	})
}
