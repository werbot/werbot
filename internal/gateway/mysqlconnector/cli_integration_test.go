package mysqlconnector

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// cliImages are the client images of the matrix by digest (Ruling G24),
// each with its command line client and its option to turn TLS off.
var cliImages = []struct{ name, image, bin, noTLS string }{
	{"mysql-8.4", "mysql:8.4.11@sha256:0f51e63e537a1f176423fa03ef559aabe6fa4372a53160a44bc7e75da7d15364", "mysql", "--ssl-mode=DISABLED"},
	{"mysql-9.7", "mysql:9.7.2@sha256:e2fa358a74ac81148e7e27d9433e4c0ab62133de8ea4428b4f39a51a4ba7d07f", "mysql", "--ssl-mode=DISABLED"},
	{"mariadb-11.8", "mariadb:11.8.8@sha256:24e76fcec8c003a0362d0dd53f4806e7e79458d7fdeaf47437760e19496f5a9c", "mariadb", "--skip-ssl"},
}

// runCLI runs the client of image in a container of its own on the host
// network against the gateway at port with args; it returns the exit code,
// the client's output and its errors (docker's pull progress among them).
func runCLI(t *testing.T, image, bin, noTLS, port string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	run := []string{"run", "--rm", "--name", "werbot-mysqlcli-" + hex.EncodeToString(suffix), "--network", "host",
		image, bin, "-h", "127.0.0.1", "-P", port, noTLS, "-u", "any"}
	cmd := exec.CommandContext(t.Context(), "docker", append(run, args...)...) //nolint:gosec // pinned images, the test's own arguments
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode(), out.String(), errs.String()
	}
	require.NoError(t, err, "docker runs")
	return 0, out.String(), errs.String()
}

func TestCLIMatrix(t *testing.T) {
	if os.Getenv("WERBOT_TEST_MYSQL_CLIENTS") != "1" {
		t.Skip("WERBOT_TEST_MYSQL_CLIENTS is not 1 (make e2e-databases)")
	}
	eachStand(t, func(t *testing.T, d standDB) {
		g := listenGW(t, d.config(t, "werbot"), passwordSecret(standPassword), gateway.SessionHooks{})
		_, port, err := net.SplitHostPort(g.addr)
		require.NoError(t, err)
		for _, c := range cliImages {
			t.Run(c.name, func(t *testing.T) {
				code, out, errs := runCLI(t, c.image, c.bin, c.noTLS, port, "-N", "-e", "SELECT 1; SELECT DATABASE()")
				if strings.Contains(errs, "caching_sha2_password") {
					t.Fatalf("the client lacks the caching_sha2_password plugin (Ruling R4): %s", errs)
				}
				require.Equal(t, 0, code, errs)
				require.Equal(t, []string{"1", "app"}, strings.Fields(out))

				code, _, errs = runCLI(t, c.image, c.bin, c.noTLS, port, "--local-infile=1", "-e", "LOAD DATA LOCAL INFILE '/etc/hosts' INTO TABLE t")
				require.NotEqual(t, 0, code, errs)
				require.Contains(t, errs, "ERROR")
				require.Equal(t, "3", value(t, d.direct(t, "werbot", standPassword), "SELECT count(*) FROM t"), "the table is unchanged")
			})
		}
	})
}

// Each client reads a session under a filter (G13): the cell it prints is
// filtered, and the client works without CLIENT_SESSION_TRACK.
func TestCLIFiltered(t *testing.T) {
	if os.Getenv("WERBOT_TEST_MYSQL_CLIENTS") != "1" {
		t.Skip("WERBOT_TEST_MYSQL_CLIENTS is not 1 (make e2e-databases)")
	}
	eachStand(t, func(t *testing.T, d standDB) {
		for _, c := range cliImages {
			t.Run(c.name, func(t *testing.T) {
				g := listenGW(t, d.config(t, "werbot"), passwordSecret(standPassword), filtered(&panFilter{}))
				_, port, err := net.SplitHostPort(g.addr)
				require.NoError(t, err)
				code, out, errs := runCLI(t, c.image, c.bin, c.noTLS, port, "-N", "-e", "SELECT 'card "+testPAN+"'; UPDATE t SET id = id")
				require.Equal(t, 0, code, errs)
				require.Equal(t, "card [pan]", strings.TrimSpace(out))
			})
		}
	})
}
