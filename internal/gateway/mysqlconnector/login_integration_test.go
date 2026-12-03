package mysqlconnector

import (
	"strings"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
)

func TestMySQLCachingSHA2WithAndWithoutTLS(t *testing.T) {
	d := mysqlStand(t)
	_, err := d.root(t).Execute("FLUSH PRIVILEGES") // empties the cache: the first login takes the full authentication
	require.NoError(t, err)
	for _, mode := range []string{"disable", "verify-ca", "verify-full"} {
		cfg := d.config(t, "werbot")
		cfg.TlsMode = mode
		g := listenGW(t, cfg, passwordSecret(standPassword), gateway.SessionHooks{})
		c, err := g.connect(t)
		require.NoError(t, err, mode)
		require.Equal(t, "werbot@%", value(t, c, "SELECT CURRENT_USER()"), mode)
		cipher := value(t, c, "SELECT VARIABLE_VALUE FROM performance_schema.session_status WHERE VARIABLE_NAME = 'Ssl_cipher'")
		require.Equal(t, mode != "disable", cipher != "", "%s: the database session is TLS unless disabled", mode)
	}

	cfg := d.config(t, "werbot")
	cfg.CaPem = foreignCA(t)
	g := listenGW(t, cfg, passwordSecret(standPassword), gateway.SessionHooks{})
	_, err = g.connect(t)
	require.Equal(t, &mysql.MyError{Code: 1105, State: "HY000", Message: "werbot: connection to mysql-stand failed"}, unwrapMy(t, err),
		"a TLS error adds nothing for the client (Ruling C9)")
	require.ErrorContains(t, g.serveErr(t), "certificate", "the gateway log has it")
}

func TestMySQLNativePassword(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		user := "werbot_native"
		if d.maria { // MariaDB's werbot is mysql_native_password
			user = "werbot"
		}
		_, err := d.direct(t, user, standPassword).Execute("DO 1")
		require.NoError(t, err)
		g := listenGW(t, d.config(t, user), passwordSecret(standPassword), gateway.SessionHooks{})
		c, err := g.connect(t)
		require.NoError(t, err)
		require.Equal(t, user+"@%", value(t, c, "SELECT CURRENT_USER()"))
		plugin := value(t, d.root(t), "SELECT plugin FROM mysql.user WHERE user = '"+user+"'")
		require.Equal(t, "mysql_native_password", plugin)
	})
}

func TestMySQLClientCert(t *testing.T) {
	eachStand(t, func(t *testing.T, d standDB) {
		cert := gateway.Secret{Kind: string(connector.CredentialClientCert),
			Value: []byte(standFile(t, "client.pem") + standFile(t, "client-key.pem"))}
		g := listenGW(t, d.config(t, "werbot_x509"), cert, gateway.SessionHooks{})
		c, err := g.connect(t)
		require.NoError(t, err)
		require.Equal(t, "werbot_x509@%", value(t, c, "SELECT CURRENT_USER()"))

		cfg := d.config(t, "werbot_x509")
		cfg.TlsMode = "disable"
		g = listenGW(t, cfg, cert, gateway.SessionHooks{})
		_, err = g.connect(t)
		require.Equal(t, &mysql.MyError{Code: 1105, State: "HY000", Message: "werbot: connection to mysql-stand failed"}, unwrapMy(t, err))
		require.ErrorContains(t, g.serveErr(t), "client certificate requires TLS")
	})
}

func TestMySQLWrongPassword(t *testing.T) {
	const wrong = "werbot-wrong-pw-91"
	eachStand(t, func(t *testing.T, d standDB) {
		g := listenGW(t, d.config(t, "werbot"), passwordSecret(wrong), gateway.SessionHooks{})
		_, err := g.connect(t)
		me := unwrapMy(t, err)
		if strings.Contains(me.Message, wrong) {
			t.Fatal("the resource password reached the client")
		}
		require.Equal(t, uint16(mysql.ER_ACCESS_DENIED_ERROR), me.Code, "the database's code is kept (Ruling C9)")
		require.Equal(t, "28000", me.State)
		require.True(t, strings.HasPrefix(me.Message, "werbot: connection to mysql-stand failed: Access denied for user 'werbot'@"), me.Message)
		if err := g.serveErr(t); err == nil || strings.Contains(err.Error(), wrong) {
			t.Fatal("the session ends with an error without the password")
		}
	})
}
