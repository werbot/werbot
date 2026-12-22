package dbtest_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

func currentUser(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var u string
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_user::text").Scan(&u))
	return u
}

func TestDBTestIsNotSuperuser(t *testing.T) {
	pool, _ := dbtest.New(t)
	var login, role string
	var super, bypass bool
	require.NoError(t, pool.QueryRow(t.Context(),
		"SELECT session_user::text, current_user::text, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = session_user").
		Scan(&login, &role, &super, &bypass))
	assert.Equal(t, "werbot_test", login)
	assert.False(t, super, "the test login is not a superuser")
	assert.False(t, bypass, "the test login does not bypass RLS")
	assert.Equal(t, "werbot_app", role)
}

// failedTB is a test that has failed, for a cleanup that asks, while the real
// test passes.
type failedTB struct{ testing.TB }

func (failedTB) Failed() bool { return true }

// A pool of New has the size of CI on any machine, and its connection string
// stays the URL, for servers and pgx.Connect.
func TestNewPool(t *testing.T) {
	pool, url := dbtest.New(t)
	assert.EqualValues(t, 4, pool.Config().MaxConns)
	assert.Equal(t, url, pool.Config().ConnString())
}

// TestNewDrops: the database goes with its test, a failed one included;
// TESTDB_KEEP keeps that of a failed test.
func TestNewDrops(t *testing.T) {
	pool, _ := dbtest.New(t)
	owner := dbtest.LoginPool(t, pool) // the login owns every test database
	for _, tc := range []struct {
		name, keep   string
		failed, kept bool
	}{
		{name: "passed"},
		{name: "failed", failed: true},
		{name: "passed, TESTDB_KEEP", keep: "1"},
		{name: "failed, TESTDB_KEEP", keep: "1", failed: true, kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TESTDB_KEEP", tc.keep)
			var name string
			t.Run("inner", func(t *testing.T) {
				var tb testing.TB = t
				if tc.failed {
					tb = failedTB{t}
				}
				p, _ := dbtest.New(tb)
				name = p.Config().ConnConfig.Database
			})
			var exists bool
			require.NoError(t, owner.QueryRow(t.Context(),
				"SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)", name).Scan(&exists))
			_, err := owner.Exec(t.Context(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize())
			require.NoError(t, err)
			assert.Equal(t, tc.kept, exists, "the database is there after its test")
		})
	}
}

// rolePoolTest checks that open gives a pool running as role that closes
// with the test that opened it.
func rolePoolTest(t *testing.T, open func(testing.TB, *pgxpool.Pool) *pgxpool.Pool, role string) {
	pool, _ := dbtest.New(t)
	var p *pgxpool.Pool
	t.Run("open", func(t *testing.T) {
		p = open(t, pool)
		assert.Equal(t, role, currentUser(t, p))
		assert.EqualValues(t, 2, p.Config().MaxConns)
	})
	assert.Error(t, p.Ping(t.Context()), "the pool closes after its test")
	assert.Equal(t, "werbot_app", currentUser(t, pool), "the source pool is untouched")
}

// TestSystemPool: the pool runs as werbot_system with 2 connections at most
// and leaves the source pool alone; its lifetime is TestSystemPoolShared.
func TestSystemPool(t *testing.T) {
	pool, _ := dbtest.New(t)
	p := dbtest.SystemPool(t, pool)
	assert.Equal(t, "werbot_system", currentUser(t, p))
	assert.EqualValues(t, 2, p.Config().MaxConns)
	assert.Equal(t, "werbot_app", currentUser(t, pool), "the source pool is untouched")
}

// TestSystemPoolShared: calls with the same pool share one system pool; it
// closes with the test that made the app pool, not with the first caller.
func TestSystemPoolShared(t *testing.T) {
	var first *pgxpool.Pool
	t.Run("owner", func(t *testing.T) {
		app, _ := dbtest.New(t)
		t.Run("first call in a subtest", func(t *testing.T) {
			first = dbtest.SystemPool(t, app)
		})
		assert.Same(t, first, dbtest.SystemPool(t, app))
		assert.Equal(t, "werbot_system", currentUser(t, first), "open after the subtest ended")
	})
	assert.Error(t, first.Ping(t.Context()), "closed with the test that made the app pool")

	t.Run("later test", func(t *testing.T) {
		app, _ := dbtest.New(t)
		second := dbtest.SystemPool(t, app)
		assert.NotSame(t, first, second)
		assert.Equal(t, "werbot_system", currentUser(t, second))
	})

	// An app pool not made by New: the pool closes with the caller.
	_, url := dbtest.New(t)
	other, err := db.Open(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(other.Close)
	var foreign *pgxpool.Pool
	t.Run("pool not made by New", func(t *testing.T) {
		foreign = dbtest.SystemPool(t, other)
		assert.Same(t, foreign, dbtest.SystemPool(t, other))
		assert.Equal(t, "werbot_system", currentUser(t, foreign))
	})
	assert.Error(t, foreign.Ping(t.Context()), "closed with the caller")
}

func TestOwnerPool(t *testing.T) { rolePoolTest(t, dbtest.OwnerPool, "werbot_owner") }

func TestLoginPool(t *testing.T) {
	rolePoolTest(t, dbtest.LoginPool, "werbot_test")
	pool, _ := dbtest.New(t)
	login := dbtest.LoginPool(t, pool)
	var pid uint32
	require.NoError(t, pool.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid))
	var query string
	require.NoError(t, login.QueryRow(t.Context(), "SELECT query FROM pg_stat_activity WHERE pid = $1", pid).Scan(&query))
	assert.Equal(t, "SELECT pg_backend_pid()", query, "the login sees the query of an app connection")
}

func TestOpenSetsAppRole(t *testing.T) {
	_, url := dbtest.New(t)
	pool, err := db.Open(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	// hold 3 connections at once: each is a new connection
	var conns []*pgxpool.Conn
	for range 3 {
		c, err := pool.Acquire(t.Context())
		require.NoError(t, err)
		conns = append(conns, c)
	}
	pids := map[uint32]bool{}
	for _, c := range conns {
		var u string
		require.NoError(t, c.QueryRow(t.Context(), "SELECT current_user::text").Scan(&u))
		assert.Equal(t, "werbot_app", u)
		pids[c.Conn().PgConn().PID()] = true
		c.Release()
	}
	assert.Len(t, pids, 3)
}

// tenantTable is the table of each Tenant field whose rows carry org_id.
var tenantTable = map[string]string{
	"Export": "org_export", "Team": "team", "Agent": "agent", "AgentRun": "agent_run", "CLISession": "cli_session",
	"Pool": "gateway", "Instance": "gateway_instance", "JoinToken": "gateway_join_token",
	"Resource": "resource", "Binding": "access_binding", "Credential": "credential", "Session": "session",
	"AccessRequest": "approval", "Grant": "access_grant", "ApprovalPolicy": "approval_policy", "Lock": "lock",
	"CommandRule": "command_rule", "CustomPolicy": "custom_policy", "MFARule": "mfa_rule", "Preset": "resource_preset",
	"PathRule": "path_rule", "TerminalRule": "terminal_rule", "IDP": "idp_oidc", "AuditSink": "audit_sink",
	"SecretStore": "secret_store", "Host": "ssh_host", "HostJoinToken": "host_join_token",
	"AgentProfile": "cli_session", "ToolCall": "agent_tool_call", "ClassRule": "command_class_rule",
	"AuditEvent": "audit_event", "MFAChallenge": "mfa_challenge", "DomainID": "org_domain",
}

func TestNewTenant(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := t.Context()
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	assert.Regexp(t, `^a-[0-9a-f]{8}$`, a.Name)
	assert.Regexp(t, `^b-[0-9a-f]{8}$`, b.Name)

	seen := map[uuid.UUID]string{}
	for _, tn := range []dbtest.Tenant{a, b} {
		v := reflect.ValueOf(tn)
		n := 0
		for i := range v.NumField() {
			f := v.Type().Field(i)
			id, ok := v.Field(i).Interface().(uuid.UUID)
			if !ok {
				continue
			}
			n++
			require.NotEqual(t, uuid.Nil, id, "%s.%s", tn.Name, f.Name)
			require.NotContains(t, seen, id, "%s.%s repeats %s", tn.Name, f.Name, seen[id])
			seen[id] = tn.Name + "." + f.Name
			var org uuid.UUID
			switch table, ok := tenantTable[f.Name]; {
			case ok:
				require.NoError(t, sys.QueryRow(ctx, "SELECT org_id FROM "+table+" WHERE id = $1", id).Scan(&org), f.Name)
			case f.Name == "Owner" || f.Name == "Admin" || f.Name == "Member":
				require.NoError(t, sys.QueryRow(ctx, "SELECT org_id FROM membership WHERE user_id = $1", id).Scan(&org), f.Name)
			case f.Name == "SSHKey":
				require.NoError(t, sys.QueryRow(ctx,
					"SELECT m.org_id FROM user_ssh_key k JOIN membership m USING (user_id) WHERE k.id = $1", id).Scan(&org))
			case f.Name == "MFAFactor":
				require.NoError(t, sys.QueryRow(ctx,
					"SELECT m.org_id FROM webauthn_credential k JOIN membership m USING (user_id) WHERE k.id = $1", id).Scan(&org))
			default: // ID
				org = id
			}
			assert.Equal(t, tn.ID, org, "%s.%s is in its own organization", tn.Name, f.Name)
		}
		assert.Len(t, tn.IDs(), n, "IDs returns every id")
		assert.NotContains(t, tn.IDs(), uuid.Nil)
		var rec, member, cliUser uuid.UUID
		require.NoError(t, sys.QueryRow(ctx, "SELECT r.org_id FROM recording r WHERE r.session_id = $1", tn.Session).Scan(&rec))
		assert.Equal(t, tn.ID, rec, "the session has a recording")
		require.NoError(t, sys.QueryRow(ctx, "SELECT user_id FROM team_member WHERE team_id = $1", tn.Team).Scan(&member))
		assert.Equal(t, tn.Member, member)
		require.NoError(t, sys.QueryRow(ctx, "SELECT user_id FROM cli_session WHERE id = $1", tn.CLISession).Scan(&cliUser))
		assert.Equal(t, tn.Member, cliUser, "the cli session is Member's")
		var orgName string
		require.NoError(t, sys.QueryRow(ctx, "SELECT name FROM organization WHERE id = $1", tn.ID).Scan(&orgName))
		assert.True(t, strings.HasPrefix(orgName, tn.Name))
	}
	assert.Empty(t, dbtest.Tenant{}.IDs())
}

// TestFixtureOrgDomain: every tenant has a verified domain of its own, which
// another organization does not see.
func TestFixtureOrgDomain(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	assert.Regexp(t, `^[0-9a-f]{8}\.example\.test$`, a.DomainName)
	assert.NotEqual(t, a.DomainName, b.DomainName)
	count := func(tn dbtest.Tenant) (n int) {
		t.Helper()
		require.NoError(t, dbx.InOrg(t.Context(), pool, a.ID, a.Owner, func(tx pgx.Tx) error {
			return tx.QueryRow(t.Context(), `SELECT count(*) FROM org_domain
				WHERE id = $1 AND domain = $2 AND verified_at IS NOT NULL AND checked_at IS NOT NULL`, tn.DomainID, tn.DomainName).Scan(&n)
		}))
		return n
	}
	require.Equal(t, 1, count(a), "control: own domain")
	assert.Zero(t, count(b))
}
