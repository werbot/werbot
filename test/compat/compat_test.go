//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/sshca"
	"github.com/werbot/werbot/test/cluster"
)

// terminateMax bounds how soon a terminate from the server ends a shell (12 §12, cluster scenario 16).
const terminateMax = 2 * time.Second

// waitingLine is the first stderr line of a person's command that waits for an approval.
var waitingLine = regexp.MustCompile(`^Waiting for approval ([0-9a-f-]{36}), timeout `)

func TestMain(m *testing.M) {
	flag.Parse()
	ctx := context.Background()
	from := os.Getenv("COMPAT_FROM")
	if from == "" {
		fmt.Fprintln(os.Stderr, "COMPAT_FROM is not set: run make compat")
		os.Exit(1)
	}
	release = strings.TrimPrefix(from, "v")
	var err error
	if rank, err = parseRank(os.Getenv("COMPAT_RANK")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	gwImage = gatewayImage(from)
	keep := fmt.Sprintf("stand left for inspection; remove it with: docker compose -p %s -f test/cluster/docker-compose.yaml down -v\n", cluster.Project())
	if home, err = os.MkdirTemp("", "werbot-compat-"); err != nil {
		fmt.Fprintf(os.Stderr, "compat home: %v\n", err)
		os.Exit(1)
	}
	// a missing release image fails the pull of gw1 and gw2 in Up: the run fails, it never skips
	if st, err = cluster.Up(ctx, cluster.Options{Env: map[string]string{"GATEWAY_IMAGE": gwImage}}); err != nil {
		fmt.Fprintf(os.Stderr, "compat stand: %v\n%s", err, keep)
		_ = os.RemoveAll(home)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(home) // alice's CLI profile: throwaway keys of this stand
	if code != 0 {
		fmt.Fprint(os.Stderr, keep)
		os.Exit(code)
	}
	if err := st.Down(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "compat stand: %v\n", err)
		os.Exit(1)
	}
}

// TestCompatGatewayEnrollsAndReceivesSnapshot: the gateways under test enroll
// with the candidate server, report the release version and stay online; they
// apply a snapshot that carries the post-release fields (host CA keys,
// revoked host serials, secret stores): a new binding opens target2 on both
// and target still runs commands. MCP tool pins stay empty: pins come only
// from a gateway that reports upstream tools.
func TestCompatGatewayEnrollsAndReceivesSnapshot(t *testing.T) {
	begin(t)
	ctx := t.Context()
	v, err := st.Edge.System.GetVersion(ctx, connect.NewRequest(&werbotv1.GetVersionRequest{}))
	require.NoError(t, err)
	// make compat builds werbot:cluster with VERSION=COMPAT_SERVER_VERSION; without it (compat-ee) the server reports dev
	require.Equal(t, serverVersion(), v.Msg.GetVersion(), "the server is the candidate built from this tree")

	gws, err := st.Edge.Gateways.ListGateways(ctx, connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	got := map[string]string{}
	for _, g := range gws.Msg.GetGateways() {
		for _, in := range g.GetInstances() {
			if g.GetName() == "pool-a" && in.GetOnline() {
				got[in.GetHostname()] = in.GetVersion()
			}
		}
	}
	require.Equal(t, map[string]string{"gw1": release, "gw2": release}, got, "online pool-a instances and their versions")

	revokedHost(t)
	secretStore(t)
	syncSnapshot(t)
	requireExec(t, target, "id")
}

// secretStore offers a Vault store to pool-a, so snapshots carry
// secret_stores; it only writes a row (no Vault is dialed). Cleanup deletes it.
func secretStore(t *testing.T) {
	t.Helper()
	stores := werbotv1connect.NewSecretStoreServiceClient(st.Edge.HTTP, st.Edge.BaseURL)
	res, err := stores.CreateSecretStore(t.Context(), connect.NewRequest(&werbotv1.CreateSecretStoreRequest{
		Name: "compat-vault", Address: "https://vault.werbot.test", AuthMethod: "jwt",
		AuthConfig: map[string]string{"role": "werbot"}, PoolIds: []string{st.PoolID.String()},
	}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := stores.DeleteSecretStore(context.Background(), connect.NewRequest(&werbotv1.DeleteSecretStoreRequest{Id: res.Msg.GetStore().GetId()}))
		assert.NoError(t, err, "delete secret store")
	})
}

// revokedHost enrolls a host through the API, which creates the host CA, and
// revokes it: snapshots now carry host_ca_keys and revoked_host_serials.
func revokedHost(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	hosts := werbotv1connect.NewHostServiceClient(st.Edge.HTTP, st.Edge.BaseURL)
	tok, err := hosts.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{Name: "compat", MaxUses: 1}))
	require.NoError(t, err)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := gossh.NewSignerFromKey(key)
	require.NoError(t, err)
	const name = "compat-host"
	sig, err := signer.Sign(rand.Reader, sshca.EnrollPayload(tok.Msg.GetToken(), name, []string{name}, signer.PublicKey()))
	require.NoError(t, err)
	en, err := hosts.Enroll(ctx, connect.NewRequest(&werbotv1.HostServiceEnrollRequest{
		Token: tok.Msg.GetToken(), Hostname: name, Principals: []string{name},
		HostKeys: []string{sshca.AuthorizedKey(signer.PublicKey())}, Signature: gossh.Marshal(sig),
	}))
	require.NoError(t, err)
	require.NotEmpty(t, en.Msg.GetHostCaKeys(), "the host CA exists")
	_, err = hosts.RevokeHost(ctx, connect.NewRequest(&werbotv1.HostServiceRevokeHostRequest{Id: en.Msg.GetHostId()}))
	require.NoError(t, err)
}

// TestCompatSSHSessionRecorded: a shell through gw1 and an exec through gw2
// end as closed sessions served by the N-1 instance, and their recordings verify.
func TestCompatSSHSessionRecorded(t *testing.T) {
	begin(t)
	sh := cluster.OpenShell(t, via(t, "gw1", "alice+"+target))
	sh.Mark(t, "compat")
	sh.Exit(t)
	requireRecorded(t, "gw1")

	out, code := cluster.Exec(t, via(t, "gw2", "alice+"+target), "hostname")
	require.Equal(t, 0, code)
	require.Equal(t, "target\n", out)
	requireRecorded(t, "gw2")
}

// requireRecorded requires the newest session of target to be served by gw,
// to end as closed and its recording to verify.
func requireRecorded(t *testing.T, gw string) {
	t.Helper()
	id, _, instance := st.LastSession(t, st.Resources[target])
	require.Equal(t, gw, instance, "gateway instance of session %s", id)
	st.WaitEnded(t, id, "closed", reportWait)
	st.WaitVerified(t, id, cluster.UploadDrain)
}

// TestCompatApprovalAndTerminate: under an approval rule a person's write
// command through gw1 prints the waiting line and runs once bob approves; a
// terminate from the server ends a shell on gw2 within terminateMax.
func TestCompatApprovalAndTerminate(t *testing.T) {
	begin(t)
	ctx := t.Context()
	rule, err := st.Edge.Policy.CreateCommandRule(ctx, connect.NewRequest(&werbotv1.CreateCommandRuleRequest{
		Name: "compat-write-approval", Subjects: &werbotv1.Subjects{AllUsers: true}, Classes: []string{"write"}, Effect: "approval",
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{st.Resources[target].String()}},
	}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := st.Edge.Policy.DeleteCommandRule(context.Background(), connect.NewRequest(&werbotv1.DeleteCommandRuleRequest{Id: rule.Msg.GetRule().GetId()}))
		assert.NoError(t, err, "delete command rule")
	})
	syncSnapshot(t)

	lines, done := startExec(t, "gw1", writeCommand)
	m := waitingLine.FindStringSubmatch(nextLine(t, lines))
	require.NotNil(t, m, "first stderr line is the waiting line")
	assert.Contains(t, nextLine(t, lines), m[1], "second stderr line links the request")
	_, err = bob.AccessRequests.Approve(ctx, connect.NewRequest(&werbotv1.ApproveRequest{Id: m[1]}))
	require.NoError(t, err)
	assert.Equal(t, "Approved", nextLine(t, lines))
	awaitEnd(t, lines, done, decisionWait)
	var ran int
	require.NoError(t, st.DB.QueryRow(ctx, `SELECT count(*) FROM session s JOIN gateway_instance gi ON gi.id = s.gateway_instance_id
		WHERE s.command = $1 AND gi.hostname = 'gw1'`, writeCommand).Scan(&ran))
	assert.Equal(t, 1, ran, "the approved command ran in one session on gw1")

	sh := cluster.OpenShell(t, via(t, "gw2", "alice+"+target))
	sh.Mark(t, "terminate")
	id := st.OpenSessionOn(t, "gw2")
	_, err = st.Edge.Sessions.TerminateSession(ctx, connect.NewRequest(&werbotv1.TerminateSessionRequest{Id: id.String(), Reason: "compat"}))
	require.NoError(t, err)
	select {
	case <-sh.Done():
	case <-time.After(terminateMax):
		t.Fatalf("shell still open %s after terminate; output:\n%s", terminateMax, sh.Output())
	}
	assert.Contains(t, sh.Output(), "Session closed: terminated")
	st.WaitEnded(t, id, "terminated", reportWait)
}

// TestCompatAgentExec: werbot mcp of the candidate runs ssh_exec through an
// N-1 gateway; the session carries the run and its ssh_exec tool call.
func TestCompatAgentExec(t *testing.T) {
	begin(t)
	a := st.StartAgent(t, home, "compat-agent", "compat")
	out, err := a.Exec(t.Context(), mcpserver.ExecInput{Resource: target, Command: "id"})
	require.NoError(t, err)
	require.Equal(t, "ok", out.Status, out.Message)

	var tool, version string
	require.NoError(t, st.DB.QueryRow(t.Context(), `SELECT c.tool, gi.version FROM session s
		JOIN agent_tool_call c ON c.id = s.tool_call_id AND c.run_id = s.agent_run_id
		JOIN gateway_instance gi ON gi.id = s.gateway_instance_id WHERE s.agent_run_id = $1`, a.RunID).Scan(&tool, &version))
	assert.Equal(t, "ssh_exec", tool, "tool call of the session")
	assert.Equal(t, release, version, "the session ran on an N-1 instance")
}
