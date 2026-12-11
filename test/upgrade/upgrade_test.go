//go:build upgrade

package upgrade

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

var (
	st          *stand
	upgradeFrom string // the beta tag, e.g. v0.2.0 (make e2e-upgrade: the newest v0.* tag)
)

func TestMain(m *testing.M) {
	flag.Parse()
	if upgradeFrom = os.Getenv("UPGRADE_FROM"); upgradeFrom == "" {
		fmt.Fprintln(os.Stderr, "UPGRADE_FROM is not set: run make e2e-upgrade")
		os.Exit(1)
	}
	tmp, err := os.MkdirTemp("", "werbot-upgrade-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "upgrade stand: %v\n", err)
		os.Exit(1)
	}
	st = &stand{env: map[string]string{"WERBOT_VERSION": upgradeFrom, "GATEWAY_VERSION": upgradeFrom, "WERBOT_HEALTHCHECK_BIN": "/werbot"}, tmp: tmp}
	ctx := context.Background()
	if err := st.compose(ctx, nil, nil, "down", "-v", "--remove-orphans"); err != nil {
		fmt.Fprintf(os.Stderr, "upgrade stand: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(tmp) // the backup of a throwaway stand
	if code != 0 {
		fmt.Fprintf(os.Stderr, "stand left for inspection; make e2e-upgrade removes it (project %s)\n", project)
		os.Exit(code)
	}
	if err := st.compose(ctx, nil, nil, "down", "-v", "--remove-orphans"); err != nil {
		fmt.Fprintf(os.Stderr, "upgrade stand: %v\n", err)
		os.Exit(1)
	}
}

// TestUpgradeFromBeta follows docs/upgrading.md#upgrade-from-the-beta: a seeded
// beta is backed up and moved to the candidate while its standalone gateway
// keeps running; every row survives, the old data reads, the beta gateway
// works (N-1), and the candidate gateway serves the new resource types.
func TestUpgradeFromBeta(t *testing.T) {
	beta := strings.TrimPrefix(upgradeFrom, "v") // release binaries report the version without "v"
	st.run(t, "up", "-d", "--wait", "postgres", "werbot")
	sd := st.seedBeta(t, beta)
	st.seed = sd

	st.run(t, "stop", "werbot") // the standalone gateway keeps running
	st.dump = st.backup(t, "werbot.dump")
	before := st.counts(t)
	require.Positive(t, before["credential"], "seed has credentials")
	require.Positive(t, before["recording"], "seed has a recording")

	// counts before any server start: werbot migrate runs alone (preflight 26: C14)
	st.env["WERBOT_VERSION"] = candidate
	delete(st.env, "WERBOT_HEALTHCHECK_BIN") // the candidate image has /werbot-server
	st.run(t, "run", "--rm", "--no-deps", "werbot", "migrate")
	assert.Equal(t, maxMigration(t), st.psql(t, "SELECT max(version_id) FROM goose_db_version"))
	after := st.counts(t)
	// Migration 00680 moves the user CAs from org_ssh_ca into org_ca
	// (purpose 'user') and drops org_ssh_ca: the one intended count change.
	moved := before["org_ssh_ca"]
	assert.NotContains(t, after, "org_ssh_ca", "00680 drops org_ssh_ca")
	assert.Equal(t, strconv.Itoa(moved), st.psql(t, "SELECT count(*) FROM org_ca WHERE purpose = 'user'"), "user CAs moved by 00680")
	delete(before, "org_ssh_ca")
	if _, ok := before["org_ca"]; ok {
		before["org_ca"] += moved
	}
	for table, n := range before {
		assert.Equal(t, n, after[table], "rows of %s", table) // a mismatch is a migration defect of its owner stage
	}
	assert.Equal(t, "0", st.psql(t, "SELECT count(*) FROM credential WHERE slot <> 'primary'"))
	assert.Equal(t, "0", st.psql(t, "SELECT count(*) FROM recording WHERE format <> 'asciicast'"))

	st.run(t, "up", "-d", "--wait", "werbot")
	alice := st.login(t, "alice@example.com", alicePassword) // the beta password
	ver, err := alice.System.GetVersion(t.Context(), connect.NewRequest(&werbotv1.GetVersionRequest{}))
	require.NoError(t, err)
	version := ver.Msg.GetVersion()
	require.Equal(t, "dev", version, "the server runs the candidate (deploy/Dockerfile VERSION=dev, preflight 26: C12)")
	v, err := alice.Sessions.VerifyRecording(t.Context(), connect.NewRequest(&werbotv1.VerifyRecordingRequest{SessionId: sd.sessionID}))
	require.NoError(t, err)
	assert.True(t, v.Msg.GetVerified(), "beta recording: %s", v.Msg.GetReason())
	assert.Subset(t, auditIDs(t, alice), sd.audit, "beta audit events")

	waitInstance(t, alice, sd.poolID, beta) // the beta gateway reconnected to the candidate (N-1)
	st.sshID(t, sd)

	st.env["GATEWAY_VERSION"] = candidate
	st.run(t, "up", "-d", "gateway")
	waitInstance(t, alice, sd.poolID, version)
	st.sshID(t, sd) // same pool host key: the identity volume survives the image switch
	st.postgresSession(t, alice, sd)
}

// TestUpgradeRestoreBackupToBeta follows docs/upgrading.md#downgrade after
// TestUpgradeFromBeta: the backup restores into a re-created database and the
// beta starts on it with the seeded data.
func TestUpgradeRestoreBackupToBeta(t *testing.T) {
	require.NotNil(t, st.seed, "needs the backup of TestUpgradeFromBeta")
	st.run(t, "stop", "werbot", "gateway")
	st.pgRestore(t, st.dump, "--list")    // the backup reads
	st.backup(t, "before-downgrade.dump") // the migrated database is kept before dropdb
	st.run(t, "exec", "-T", "postgres", "dropdb", "-U", "werbot", "--force", "werbot")
	st.run(t, "exec", "-T", "postgres", "createdb", "-U", "werbot", "werbot")
	st.pgRestore(t, st.dump, "-U", "werbot", "-d", "werbot")

	st.env["WERBOT_VERSION"] = upgradeFrom
	st.env["WERBOT_HEALTHCHECK_BIN"] = "/werbot"
	st.run(t, "up", "-d", "--wait", "werbot")
	alice := st.login(t, "alice@example.com", alicePassword)
	ver, err := alice.System.GetVersion(t.Context(), connect.NewRequest(&werbotv1.GetVersionRequest{}))
	require.NoError(t, err)
	assert.Equal(t, strings.TrimPrefix(upgradeFrom, "v"), ver.Msg.GetVersion())
	res, err := alice.Resources.ListResources(t.Context(), connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	assert.Len(t, res.Msg.GetResources(), len(st.seed.resources))
}

// backup writes the custom-format dump of docs/upgrading.md#backup to name under tmp and returns its path.
func (s *stand) backup(t *testing.T, name string) string {
	t.Helper()
	dump := filepath.Join(s.tmp, name)
	f, err := os.Create(dump) //nolint:gosec // path under the stand temp directory
	require.NoError(t, err)
	defer f.Close() //nolint:errcheck // Sync reports the write errors
	require.NoError(t, s.compose(t.Context(), nil, f, "exec", "-T", "postgres", "pg_dump", "-U", "werbot", "-Fc", "werbot"))
	require.NoError(t, f.Sync())
	info, err := f.Stat()
	require.NoError(t, err)
	require.Positive(t, info.Size(), "empty backup")
	return dump
}

// pgRestore runs pg_restore with args and the dump on stdin, as docs/upgrading.md#downgrade does.
func (s *stand) pgRestore(t *testing.T, dump string, args ...string) {
	t.Helper()
	f, err := os.Open(dump) //nolint:gosec // a backup this package wrote
	require.NoError(t, err)
	defer f.Close() //nolint:errcheck // read only
	require.NoError(t, s.compose(t.Context(), f, nil, append([]string{"exec", "-T", "postgres", "pg_restore"}, args...)...))
}

// counts maps every table of schema public, except goose_db_version and the
// River tables, to its row count (a partitioned table counts its partitions).
func (s *stand) counts(t *testing.T) map[string]int {
	t.Helper()
	out := s.psql(t, `SELECT tablename || ' ' || (xpath('/row/c/text()',
		query_to_xml(format('SELECT count(*) AS c FROM public.%I', tablename), false, true, '')))[1]::text
		FROM pg_tables WHERE schemaname = 'public' AND tablename <> 'goose_db_version' AND tablename NOT LIKE 'river\_%'`)
	counts := map[string]int{}
	for line := range strings.Lines(out) {
		name, n, ok := strings.Cut(strings.TrimSpace(line), " ")
		require.True(t, ok, "count line %q", line)
		c, err := strconv.Atoi(n)
		require.NoError(t, err)
		counts[name] = c
	}
	require.NotEmpty(t, counts)
	return counts
}

// migrationFile is a goose migration of migrations/: the version is its number.
var migrationFile = regexp.MustCompile(`^(\d+)_.*\.sql$`)

// maxMigration is the highest migration number in migrations/, as goose stores it.
func maxMigration(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "migrations"))
	require.NoError(t, err)
	maxV := 0
	for _, e := range entries {
		if m := migrationFile.FindStringSubmatch(e.Name()); m != nil {
			n, err := strconv.Atoi(m[1])
			require.NoError(t, err)
			maxV = max(maxV, n)
		}
	}
	require.Positive(t, maxV)
	return strconv.Itoa(maxV)
}

// waitVerified waits until a session of resource has a recording that
// verifies and returns its id (the upload runs after the session ends).
func waitVerified(t testing.TB, a api, resource string) string {
	t.Helper()
	var id string
	require.NoError(t, poll(uploadDrain, func(ctx context.Context) error {
		res, err := a.Sessions.ListSessions(ctx, connect.NewRequest(&werbotv1.ListSessionsRequest{ResourceId: resource}))
		if err != nil {
			return err
		}
		for _, s := range res.Msg.GetSessions() {
			v, err := a.Sessions.VerifyRecording(ctx, connect.NewRequest(&werbotv1.VerifyRecordingRequest{SessionId: s.GetId()}))
			if err == nil && v.Msg.GetVerified() {
				id = s.GetId()
				return nil
			}
		}
		return errors.New("no verified recording yet")
	}))
	return id
}

// postgresSession adds a postgres resource (a type the beta gateway does not
// serve) on pool edge, runs one query through the candidate gateway and waits
// for the session's query log.
func (s *stand) postgresSession(t *testing.T, alice api, sd *seed) {
	t.Helper()
	id := createResource(t, alice, "pg", "postgres", sd.poolID, nil,
		&postgresv1.Config{Host: "postgres", Database: "werbot", Sslmode: "disable", Username: "werbot"}, postgresPassword)
	me, err := alice.Auth.GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err)
	bind(t, alice, me.Msg.GetUser().GetId(), id)
	addr := s.addr(t, "gateway", 2222)
	require.NoError(t, poll(startMax, func(ctx context.Context) error {
		c, err := sd.dial(addr, "alice+pg")
		if err != nil {
			return err
		}
		defer c.Close() //nolint:errcheck // the query result decides
		// no password: the gateway holds the credential
		cfg, err := pgx.ParseConfig("postgres://alice@pg:5432/werbot?sslmode=disable")
		if err != nil {
			return err
		}
		cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
		cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return c.Dial("tcp", "pg:5432") }
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			return err
		}
		defer conn.Close(context.Background()) //nolint:errcheck // the query result decides
		var one int
		return conn.QueryRow(ctx, "SELECT 1").Scan(&one)
	}))
	require.NoError(t, poll(uploadDrain, func(context.Context) error {
		n := s.psql(t, `SELECT count(*) FROM recording r JOIN session ss ON ss.id = r.session_id
			WHERE ss.resource_id = '`+id+`' AND r.format = 'querylog' AND r.bytes > 0`) // id from the API
		if n == "0" {
			return errors.New("no query log yet")
		}
		return nil
	}))
}
