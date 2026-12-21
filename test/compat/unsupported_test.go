//go:build compat

package compat

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/test/cluster"
)

const (
	enrollWait  = 60 * time.Second // enroll, tunnel and the first heartbeat of the control gateway
	refusedWait = 30 * time.Second // the refused container logs its error
	runWait     = 2 * time.Minute  // docker run, with a pull of the image when it is missing
)

// joinPool is a new pool with a one-use join token.
type joinPool struct{ id, tokenID, token string }

// TestCompatRejectsUnsupportedGateway: a gateway three minors behind
// (COMPAT_UNSUPPORTED, v1.0 under a 1.3 server) is refused at enroll: its log
// carries the refusal, its pool has no instance and the join token is not
// spent. Positive control: the same docker run recipe with the image under
// test (gw1's) enrolls into a pool of its own. The extra gateways run in the
// stand's network on their own data and leave the stand's pool alone (gw1 and
// gw2 have fixed addresses and enrolled volumes).
func TestCompatRejectsUnsupportedGateway(t *testing.T) {
	requireVersioned(t)
	image := os.Getenv("COMPAT_UNSUPPORTED")
	if image == "" {
		t.Skip("COMPAT_UNSUPPORTED is not set: no gateway three minors behind")
	}
	_, tag, found := strings.CutLast(image, ":")
	require.True(t, found, "COMPAT_UNSUPPORTED %q is an image reference with a tag", image)
	minimum, err := defaultMinimum(serverVersion())
	require.NoError(t, err)
	begin(t)
	network := standNetwork(t)

	ctl := newJoinPool(t, "compat-ctl")
	runGateway(t, network, gwImage, "ctl", ctl.token)
	require.True(t, within(enrollWait, func() bool { return online(t, ctl.id, "ctl") }), "control gateway %s did not come online", gwImage)
	require.Equal(t, int32(1), tokenUses(t, ctl), "the control gateway spent its token")
	removeContainer("ctl") // one tunnel stream less before the next stand check

	bad := newJoinPool(t, "compat-n3")
	runGateway(t, network, image, "n3", bad.token)
	want := refusal(tag, minimum)
	require.True(t, within(refusedWait, func() bool { return strings.Contains(containerLogs(t, "n3"), want) }),
		"the log of %s does not carry %q:\n%s", image, want, containerLogs(t, "n3"))
	assert.Empty(t, pool(t, bad.id).GetInstances(), "no instance of the refused gateway")
	assert.Zero(t, tokenUses(t, bad), "the refused gateway spent no token use")
}

// newJoinPool creates a pool and a join token for one use; Cleanup deletes the pool.
func newJoinPool(t *testing.T, name string) joinPool {
	t.Helper()
	ctx := context.Background()
	gw, err := st.Edge.Gateways.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: name}))
	require.NoError(t, err)
	p := joinPool{id: gw.Msg.GetGateway().GetId()}
	t.Cleanup(func() {
		_, err := st.Edge.Gateways.DeleteGateway(context.Background(), connect.NewRequest(&werbotv1.DeleteGatewayRequest{Id: p.id}))
		assert.NoError(t, err, "delete pool %s", name)
	})
	tok, err := st.Edge.Gateways.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.CreateJoinTokenRequest{
		GatewayId: p.id, MaxUses: 1, ExpiresIn: durationpb.New(time.Hour),
	}))
	require.NoError(t, err)
	p.tokenID, p.token = tok.Msg.GetId(), tok.Msg.GetToken()
	return p
}

// tokenUses is how often the join token of p has been spent.
func tokenUses(t testing.TB, p joinPool) int32 {
	t.Helper()
	res, err := st.Edge.Gateways.ListJoinTokens(context.Background(), connect.NewRequest(&werbotv1.ListJoinTokensRequest{GatewayId: p.id}))
	require.NoError(t, err)
	for _, tok := range res.Msg.GetTokens() {
		if tok.GetId() == p.tokenID {
			return tok.GetUses()
		}
	}
	require.Failf(t, "token not listed", "id %s", p.tokenID)
	return 0
}

// standNetwork is the compose network gw1 sits on, the one that reaches nginx.
func standNetwork(t testing.TB) string {
	t.Helper()
	for _, n := range st.Container(t, "gw1").Networks {
		if strings.HasSuffix(n, "_public") {
			return n
		}
	}
	t.Fatal("gw1 is not on the public network of the stand")
	return ""
}

// containerName is the docker name of an extra gateway; make compat removes
// these names, too, when a run ends without Cleanup.
func containerName(suffix string) string { return cluster.Project() + "-" + suffix }

// runGateway starts image as a gateway that enrolls with token over the
// stand's network and removes it in Cleanup. The token reaches the container
// through the environment of docker, never through its arguments.
func runGateway(t testing.TB, network, image, suffix, token string) {
	t.Helper()
	name := containerName(suffix)
	removeContainer(suffix) // a leftover of a killed run
	args := []string{"run", "-d", "--name", name, "--hostname", suffix, "--network", network,
		"-e", "WERBOT_GATEWAY_SERVER_URL=http://nginx", "-e", "WERBOT_GATEWAY_JOIN_TOKEN",
		"-e", "WERBOT_GATEWAY_DATA_DIR=/home/nonroot/gateway", "-e", "WERBOT_GATEWAY_NAME=" + suffix,
		image, "gateway", "--insecure-enroll"}
	ctx, cancel := context.WithTimeout(t.Context(), runWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // fixed binary, arguments from the harness
	cmd.Env = append(os.Environ(), "WERBOT_GATEWAY_JOIN_TOKEN="+token)
	out, err := cmd.CombinedOutput()
	t.Cleanup(func() { removeContainer(suffix) })
	require.NoError(t, err, "docker run %s: %s", image, out)
}

func removeContainer(suffix string) {
	_ = exec.Command("docker", "rm", "-f", "-v", containerName(suffix)).Run() //nolint:gosec // fixed binary, name from the harness
}

// containerLogs is the output of an extra gateway so far (stdout and stderr).
func containerLogs(t testing.TB, suffix string) string {
	t.Helper()
	out, err := exec.Command("docker", "logs", containerName(suffix)).CombinedOutput() //nolint:gosec // fixed binary, name from the harness
	require.NoError(t, err, "docker logs: %s", out)
	return string(out)
}
