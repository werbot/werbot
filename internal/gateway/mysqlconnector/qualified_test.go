package mysqlconnector

import (
	"testing"

	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

func TestUseInTextQualifiesLaterTables(t *testing.T) {
	pdp := &connectortest.PDP{}
	g := serveGW(t, gwOpts{cfg: func(c *mysqlv1.Config) { c.SecretTables = []string{"app2.secrets"} },
		hooks: gateway.SessionHooks{PDP: pdp}})
	_, err := g.cli.Execute("USE app2; SELECT * FROM secrets")
	require.NoError(t, err)
	req := pdp.Last(t)
	require.Equal(t, []string{"read", "secrets"}, req.Classes, "the table after the USE is app2.secrets")
	require.Equal(t, []string{"app2.*", "app2.secrets"}, req.Tables)
}

func TestGrantLevelDatabaseChecked(t *testing.T) {
	g := serveGW(t, gwOpts{cfg: allowing("app")})
	// in order: the fake database takes the rest of a text starting with USE as its database name
	for _, c := range [][2]string{
		{"GRANT SELECT ON prod.* TO x", "werbot: database prod is not allowed"},
		{"GRANT SELECT ON prod.t TO x", "werbot: database prod is not allowed"},
		{"GRANT EXECUTE ON PROCEDURE prod.p TO x", "werbot: database prod is not allowed"},
		{"REVOKE SELECT ON prod.* FROM x", "werbot: database prod is not allowed"},
		{"GRANT SELECT ON *.* TO x", errOpaqueText},
		{"SELECT 1; SELECT * FROM prod.t", "werbot: database prod is not allowed"},
		{"/*M! SELECT * FROM prod.t */", errOpaqueText},
		{"SELECT * FROM t; USE app; SELECT * FROM t", ""},
		{"GRANT SELECT ON app.* TO x", ""},
		{"GRANT SELECT ON t TO x", ""},
		{"SELECT 1; /*M! SELECT * FROM app.t */", errOpaqueText},
		{"USE app; SELECT * FROM prod.t", "werbot: database prod is not allowed"},
		{"USE app; SELECT * FROM t; SELECT * FROM t2", ""},
	} {
		q, want := c[0], c[1]
		_, err := g.cli.Execute(q)
		if want == "" {
			require.NoError(t, err, q)
			continue
		}
		require.Equal(t, deniedErr(want), unwrapMy(t, err), q)
		require.False(t, sent(g.db, q), q)
	}
}
