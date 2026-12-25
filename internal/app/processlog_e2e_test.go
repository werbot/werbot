//go:build !windows

package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestProcessLog: in a built server and a built gateway, what goes through the
// default logger of slog or of the log package follows WERBOT_LOG_FORMAT and
// WERBOT_LOG_LEVEL like every other line.
func TestProcessLog(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "logprobe")
	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "./testdata/logprobe").CombinedOutput() //nolint:gosec // fixed package, output in the test temp dir
	require.NoError(t, err, string(out))

	for _, level := range []string{"info", "error"} {
		t.Run(level, func(t *testing.T) {
			server, gateway := runLogprobe(t, bin, level)
			for name, lines := range map[string][]map[string]any{"server": server, "gateway": gateway} {
				var seen []string
				for _, l := range lines {
					seen = append(seen, l["level"].(string)+" "+l["msg"].(string))
				}
				if level == "error" {
					for _, l := range lines {
						assert.Equal(t, "ERROR", l["level"], "%s: %v", name, l)
					}
					continue
				}
				assert.Contains(t, seen, "INFO logprobe slog info", name)
				assert.Contains(t, seen, "ERROR logprobe log line of "+name, name)
			}
			var hooks, panics []map[string]any
			for _, l := range server {
				switch msg := l["msg"].(string); {
				case msg == "session hook failed":
					hooks = append(hooks, l)
				case strings.HasPrefix(msg, "http: panic serving "):
					panics = append(panics, l)
				}
			}
			// the client may send the GET again on a new connection
			require.NotEmpty(t, panics, "net/http reports the panic at every level")
			assert.Equal(t, "ERROR", panics[0]["level"])
			assert.Contains(t, panics[0]["msg"], "logprobe panic")
			require.Len(t, hooks, 1)
			assert.Equal(t, "ERROR", hooks[0]["level"])
			assert.Equal(t, string(sdk.FeatureSAML), hooks[0]["feature"])
		})
	}
}

// runLogprobe runs a server and a gateway of bin until the server has served
// the page that panics and closed one session, stops both and returns the lines
// each wrote to stdout and stderr, every one of which has to be JSON.
func runLogprobe(t *testing.T, bin, level string) (server, gateway []map[string]any) {
	t.Helper()
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	storeLicense(t, pool, []string{string(sdk.FeatureSAML)}, time.Now().AddDate(1, 0, 0))

	httpAddr, internal := freeAddr(t), freeAddr(t)
	logging := []string{"PATH=" + os.Getenv("PATH"), "WERBOT_ENV=development", "WERBOT_LOG_FORMAT=json", "WERBOT_LOG_LEVEL=" + level,
		"LOGPROBE_ISSUER_KEY=" + base64.StdEncoding.EncodeToString(testLicenseKey.Public().(ed25519.PublicKey))}
	url := "http://" + httpAddr
	stopServer := startProcess(t, bin, "server", append(logging,
		"WERBOT_DATABASE_URL="+dbURL, "WERBOT_HTTP_ADDR="+httpAddr, "WERBOT_PUBLIC_URL="+url, "WERBOT_SECRET_KEY="+testSecretKey,
		"WERBOT_GATEWAY_ADDR="+freeAddr(t), "WERBOT_INTERNAL_ADDR="+internal, "WERBOT_INTERNAL_URL=https://"+internal,
		"WERBOT_DATA_DIR="+t.TempDir()))
	require.Eventually(t, func() bool {
		res, err := http.Get(url + "/readyz")
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusOK
	}, 30*time.Second, 50*time.Millisecond)

	ctx := context.Background()
	hc, _ := jarClient(t, http.DefaultTransport)
	_, err := werbotv1connect.NewAuthServiceClient(hc, url).Setup(ctx, connect.NewRequest(proto.CloneOf(ownerSetup)))
	require.NoError(t, err)
	res, err := hc.Get(url + "/api/ee/logprobe/")
	if err == nil {
		_ = res.Body.Close()
	}
	require.Error(t, err, "the panic cuts the connection")
	gws := werbotv1connect.NewGatewayServiceClient(hc, url)
	gw, err := gws.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "gw"}))
	require.NoError(t, err)
	tok, err := gws.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: gw.Msg.GetGateway().GetId(), MaxUses: 1}))
	require.NoError(t, err)
	stopGateway := startProcess(t, bin, "gateway", append(logging,
		"WERBOT_GATEWAY_SERVER_URL="+url, "WERBOT_GATEWAY_JOIN_TOKEN="+tok.Msg.GetToken(), "WERBOT_GATEWAY_DATA_DIR="+t.TempDir(),
		"WERBOT_GATEWAY_SSH_ADDR="+freeAddr(t), "WERBOT_GATEWAY_DRAIN_TIMEOUT=1s"))

	var org, instance uuid.UUID
	require.Eventually(t, func() bool {
		return sys.QueryRow(ctx, "SELECT org_id, id FROM gateway_instance WHERE last_seen_at IS NOT NULL").Scan(&org, &instance) == nil
	}, 30*time.Second, 50*time.Millisecond, "gateway online")
	// the gateway does not report this session: its next heartbeat closes it
	var id uuid.UUID
	require.NoError(t, sys.QueryRow(ctx, `INSERT INTO session (org_id, client_ip, started_at, gateway_instance_id)
		VALUES ($1, '10.0.0.2', now() - interval '2 minutes', $2) RETURNING id`, org, instance).Scan(&id))
	require.Eventually(t, func() bool {
		var ended bool
		require.NoError(t, sys.QueryRow(ctx, "SELECT ended_at IS NOT NULL FROM session WHERE id = $1", id).Scan(&ended))
		return ended
	}, time.Minute, 100*time.Millisecond)

	gateway = stopGateway()
	return stopServer(), gateway
}

// startProcess starts bin with arg and only the variables env; stop ends it and
// returns its lines.
func startProcess(t *testing.T, bin, arg string, env []string) (stop func() []map[string]any) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(t.Context(), bin, arg) //nolint:gosec // the binary the test built
	cmd.Env, cmd.Stdout, cmd.Stderr = env, &out, &errOut
	require.NoError(t, cmd.Start())
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Logf("%s stdout:\n%s\nstderr:\n%s", arg, out.String(), errOut.String())
		}
	})
	return func() (lines []map[string]any) {
		t.Helper()
		require.NoError(t, cmd.Process.Signal(os.Interrupt))
		err := cmd.Wait()
		stopped = true
		require.NoError(t, err, "%s: %s%s", arg, out.String(), errOut.String())
		for s := range strings.Lines(out.String() + errOut.String()) {
			var line map[string]any
			if assert.NoError(t, json.Unmarshal([]byte(s), &line), "%s: not JSON: %s", arg, s) {
				lines = append(lines, line)
			}
		}
		return lines
	}
}
