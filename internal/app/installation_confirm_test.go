package app

import (
	"bytes"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/system"
)

// confirmStand is a database with an instance admin and the command in an environment.
type confirmStand struct {
	pool, sys *pgxpool.Pool
	dbURL     string
	admin     string // email
}

func newConfirmStand(t *testing.T) confirmStand {
	t.Helper()
	pool, dbURL := dbtest.New(t)
	s := confirmStand{pool: pool, sys: dbtest.SystemPool(t, pool), dbURL: dbURL}
	require.NoError(t, s.sys.QueryRow(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1 RETURNING email",
		dbtest.NewTenant(t, pool, "a").Admin).Scan(&s.admin))
	return s
}

// confirm runs the command under publicURL with vars besides the usual.
func (s confirmStand) confirm(t *testing.T, publicURL string, vars map[string]string, args ...string) (string, error) {
	t.Helper()
	all := markedEnv(t, s.dbURL, publicURL)
	maps.Copy(all, vars)
	var out bytes.Buffer
	err := Run(t.Context(), append([]string{"installation", "confirm", "--by", s.admin}, args...), env(all), &out)
	return out.String(), err
}

var acceptCode = regexp.MustCompile(`(?m)^  werbot-server installation confirm --by (\S+) --accept ([0-9a-f]{8})$`)

// codeIn is the code of the ready line in out.
func codeIn(t *testing.T, out string) string {
	t.Helper()
	m := acceptCode.FindStringSubmatch(out)
	require.NotNil(t, m, out)
	return m[2]
}

// TestInstallationConfirm: what the command says in each case, and that it changes
// nothing before it gets the code.
func TestInstallationConfirm(t *testing.T) {
	s := newConfirmStand(t)
	off := map[string]string{"WERBOT_OUTBOUND": "off"}
	const stays = "WERBOT_OUTBOUND is off: the server stays held until it starts without it."

	for _, vars := range []map[string]string{nil, off} {
		out, err := s.confirm(t, testPublicURL, vars)
		require.NoError(t, err)
		assert.Contains(t, out, "No server of this version has run on this database yet.")
	}
	bound, _ := recordedMarks(t, s.sys)
	assert.Empty(t, bound)

	_, err := s.sys.Exec(t.Context(), "UPDATE installation SET bound_to = '{}'")
	require.NoError(t, err)
	out, err := s.confirm(t, testPublicURL, off)
	require.ErrorContains(t, err, "nothing was confirmed yet")
	assert.Contains(t, out, "The installation was never confirmed.")
	assert.Contains(t, out, "  address: localhost:8080\n")
	assert.Regexp(t, `A confirmation sets off:\n  the deletions by age \(recordings, audit events\), where a retention is set\n  gateways on other hosts that connect again by themselves, with the certificate that this database knows: 1\n  the first of these certificates ends on .* are lost\.\n`+regexp.QuoteMeta(stays), out, "nothing else waits")
	assert.Contains(t, out, stays)

	assert.NotContains(t, changeText(system.Standing{Now: system.Binding{Database: 1}}), "cluster:", "its number cannot be read")
	confirmFor(t, s.sys, "localhost:8080")
	before, _ := recordedMarks(t, s.sys)
	out, err = s.confirm(t, testPublicURL, off)
	require.NoError(t, err)
	assert.Contains(t, out, "Nothing to confirm: this is the database of the installation, and its address is localhost:8080.\n"+stays)

	insertJob(t, s.pool, system.LicenseUsageArgs{})
	org := dbtest.Org(t, s.pool)
	dbtest.Instance(t, s.pool, org, dbtest.Gateway(t, s.pool, org, "edge"))
	_, err = s.sys.Exec(t.Context(), "UPDATE organization SET name = E'Acme\\x1b[2J', state = 'pending_deletion', purge_after = '2027-02-03 04:05Z' WHERE id = $1", org)
	require.NoError(t, err)
	out, err = s.confirm(t, "http://localhost:9090", nil)
	require.EqualError(t, err, "nothing was confirmed yet")
	assert.Contains(t, out, "This is another database or address than the confirmed one:\n  address: localhost:9090, before localhost:8080\n")
	assert.NotContains(t, out, "database:", "it has not changed")
	assert.Contains(t, out, "other jobs in the queue: 1\n")
	assert.NotContains(t, out, "emails in the queue")
	assert.NotContains(t, out, "new password", "no module rotation")
	assert.Contains(t, out, `organization "Acme\x1b[2J" is deleted for good from 2027-02-03 04:05 UTC on`)
	assert.Contains(t, out, "connect again by themselves, with the certificate that this database knows: ")
	assert.Regexp(t, `  the first of these certificates ends on 20\d\d-\d\d-\d\d \d\d:\d\d UTC\. After that, the end and the last part of the recording of each session that was open at the stop are lost\.\n`, out)
	code := codeIn(t, out)

	out, err = s.confirm(t, otherPublicURL, nil, "--accept", code)
	require.EqualError(t, err, `the code "`+code+`" is for another change: nothing was confirmed`)
	assert.Contains(t, out, "that you have to connect again, as the host name has changed: ")
	assert.NotContains(t, out, "the first of these certificates", "it does not matter under another name")
	assert.NotEqual(t, code, codeIn(t, out))
	after, _ := recordedMarks(t, s.sys)
	assert.Equal(t, before, after)

	out, err = s.confirm(t, "http://localhost:9090", off, "--accept", code)
	require.NoError(t, err)
	assert.Contains(t, out, "Confirmed: localhost:9090. A server that waits goes on within 10s")
	assert.Contains(t, out, stays)
	after, _ = recordedMarks(t, s.sys)
	assert.NotEqual(t, before, after)

	s.admin = "nobody@example.test"
	_, err = s.confirm(t, otherPublicURL, nil)
	require.ErrorContains(t, err, `"nobody@example.test" is not the email of an instance admin`)
}

// TestConfirmBeforeStart: after a change that was confirmed in the new environment the
// next start does not stop, without a server that ran at the time.
func TestConfirmBeforeStart(t *testing.T) {
	s := newConfirmStand(t)
	startMarked(t, s.dbURL, testPublicURL, nil).stop()
	out, err := s.confirm(t, otherPublicURL, nil)
	require.Error(t, err)
	_, err = s.confirm(t, otherPublicURL, nil, "--accept", codeIn(t, out))
	require.NoError(t, err)

	acts := startMarked(t, s.dbURL, otherPublicURL, nil)
	acts.requireActs(t)
	assert.Empty(t, said(t, acts.log.String(), "installation is not confirmed"))
	startMarked(t, s.dbURL, testPublicURL, nil).requireStopped(t) // control: the old address
}

// TestConfirmReleasesRunningServer: the command in a process of its own lets a held
// server in another process go on within 10 s.
func TestConfirmReleasesRunningServer(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "werbot-server")
	built, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/werbot-server").CombinedOutput() //nolint:gosec // fixed package, output in the test temp dir
	require.NoError(t, err, string(built))
	s := newConfirmStand(t)
	confirmFor(t, s.sys, "localhost:8080")
	insertJob(t, s.pool, system.LicenseUsageArgs{})
	vars := markedEnv(t, s.dbURL, otherPublicURL)
	vars["WERBOT_INTERNAL_ADDR"], vars["WERBOT_GEOIP_URL"] = freeAddr(t), "http://127.0.0.1:1/%s" // no request leaves the test
	environ := []string{"PATH=" + os.Getenv("PATH")}
	for k, v := range vars {
		environ = append(environ, k+"="+v)
	}
	stop := startProcess(t, bin, "server", environ)
	replica{api: "http://" + vars["WERBOT_HTTP_ADDR"]}.healthy(t)
	require.Eventually(t, func() bool { _, stopped := recordedMarks(t, s.sys); return stopped != "" }, 5*time.Second, 50*time.Millisecond)

	command := func(args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), bin, append([]string{"installation", "confirm", "--by", s.admin}, args...)...) //nolint:gosec // the binary the test built
		cmd.Env = environ
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := command()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 1, exit.ExitCode())
	assert.False(t, riverRan(t, s.pool))
	out, err = command("--accept", codeIn(t, out))
	require.NoError(t, err, out)
	assert.Eventually(t, func() bool { return riverRan(t, s.pool) }, heldPoll+3*time.Second, 100*time.Millisecond)
	stop()
}

// A backup can be older than its partitions reach: the command makes that of its event,
// as a server does at its start.
func TestConfirmOldPartitions(t *testing.T) {
	s := newConfirmStand(t)
	confirmFor(t, s.sys, "localhost:8080")
	out, err := s.confirm(t, otherPublicURL, nil)
	require.Error(t, err)
	partition := "audit_event_" + time.Now().UTC().Format("200601")
	_, err = dbtest.OwnerPool(t, s.pool).Exec(t.Context(), "DROP TABLE "+partition)
	require.NoError(t, err)
	for _, args := range [][]string{nil, {"--accept", "00000000"}} {
		_, err = s.confirm(t, otherPublicURL, nil, args...)
		require.ErrorContains(t, err, "nothing was confirmed")
		assert.Zero(t, countRows(t, s.sys, "SELECT count(*) FROM pg_class WHERE relname = $1", partition), "without the right code nothing is written")
	}
	_, err = s.confirm(t, otherPublicURL, nil, "--accept", codeIn(t, out))
	require.NoError(t, err)
	assert.Equal(t, 1, countRows(t, s.sys, "SELECT count(*) FROM "+partition+" WHERE action = 'installation.confirm'"))
}

// TestConfirmNotInDeploy: a deployment that confirms by itself would confirm a copy.
func TestConfirmNotInDeploy(t *testing.T) {
	files, deploy := 0, os.DirFS("../../deploy")
	require.NoError(t, fs.WalkDir(deploy, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		b, err := fs.ReadFile(deploy, path)
		assert.NotRegexp(t, `installation[\s"',\]\[-]+confirm`, string(b), path)
		return err
	}))
	assert.Positive(t, files)
}
