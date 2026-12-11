package mongoconnector

import (
	"context"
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

// mongoImage is the image of the stand's server, whose mongosh the matrix
// runs (Ruling G24).
const mongoImage = "mongo:8.0.34@sha256:b9924c330a8bbc5800fe9c69f04a84e221eca7b28fd049a0354147d9908fa142"

// runMongosh runs mongosh in a container of its own on the host network
// against uri with args; it returns the exit code, the output and the
// errors (docker's pull progress among them).
func runMongosh(t *testing.T, uri string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	run := []string{"run", "--rm", "--name", "werbot-mongocli-" + hex.EncodeToString(suffix), "--network", "host",
		mongoImage, "mongosh", "--quiet", uri}
	// not canceled with the test: a cleanup runs it after t.Context() ends
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "docker", append(run, args...)...) //nolint:gosec // a pinned image, the test's own arguments
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode(), out.String(), errs.String()
	}
	require.NoError(t, err, "docker runs")
	return 0, out.String(), errs.String()
}

func TestMongoshClients(t *testing.T) {
	if os.Getenv("WERBOT_TEST_NOSQL_CLIENTS") != "1" {
		t.Skip("WERBOT_TEST_NOSQL_CLIENTS is not 1 (make e2e-databases)")
	}
	g := standGW(t, standPassword, gateway.SessionHooks{})
	_, port, err := net.SplitHostPort(g.addr)
	require.NoError(t, err)
	db := randomName(t)
	uri := "mongodb://127.0.0.1:" + port + "/?directConnection=true"
	code, out, errs := runMongosh(t, uri, "--eval",
		`const d = db.getSiblingDB("`+db+`"); d.t.insertOne({a: 1}); print(d.t.countDocuments({})); print(db.hello().setName === undefined); void d.dropDatabase()`)
	require.Equal(t, 0, code, errs)
	require.Equal(t, []string{"1", "true"}, strings.Fields(out), "a write, a read and a hello without the topology")

	code, out, errs = runMongosh(t, "mongodb://app:"+standPassword+"@127.0.0.1:"+port+"/?directConnection=true", "--eval", "db.runCommand({ping: 1})")
	require.NotEqual(t, 0, code)
	require.Contains(t, out+errs, "authentication is handled by werbot")
}

// mongosh reads through a filtered session what the filter leaves of a
// document: a string holding a PAN masked, a number holding one null.
func TestMongoshFiltered(t *testing.T) {
	if os.Getenv("WERBOT_TEST_NOSQL_CLIENTS") != "1" {
		t.Skip("WERBOT_TEST_NOSQL_CLIENTS is not 1 (make e2e-databases)")
	}
	db := randomName(t)
	read := `printjson(db.getSiblingDB("` + db + `").t.findOne({}, {_id: 0}))`
	uriOf := func(g *gw) string {
		_, port, err := net.SplitHostPort(g.addr)
		require.NoError(t, err)
		return "mongodb://127.0.0.1:" + port + "/?directConnection=true"
	}
	plain := uriOf(standGW(t, standPassword, gateway.SessionHooks{}))
	t.Cleanup(func() { _, _, _ = runMongosh(t, plain, "--eval", `void db.getSiblingDB("`+db+`").dropDatabase()`) })
	code, out, errs := runMongosh(t, plain, "--eval",
		`db.getSiblingDB("`+db+`").t.insertOne({card: "`+testPAN+`", n: NumberLong("`+testPAN+`")}); `+read)
	require.Equal(t, 0, code, errs)
	require.Contains(t, out, testPAN, "positive control")

	filtered := uriOf(standGW(t, standPassword, gateway.SessionHooks{Filter: gateway.NewFilter(&panFilter{})}))
	code, out, errs = runMongosh(t, filtered, "--eval", read)
	require.Equal(t, 0, code, errs)
	require.NotContains(t, out, testPAN)
	require.Contains(t, out, "[pan]")
	require.Contains(t, out, "n: null")
}
