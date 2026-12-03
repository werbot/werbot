//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/anypb"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/test/cluster"
)

const (
	kinds          = "compat-kinds"          // ssh resource of the post-release features, on target
	targetPassword = "werbot-target"         //nolint:gosec // test-only: the target's password in docker-compose.yaml
	pgPassword     = "compat-pg-secret-41d7" //nolint:gosec // test-only: never used, only looked for in refusals
	hostCertError  = "gateway does not support host certificates"
)

// TestCompatNewKindsFailClosed: the N-1 gateways fail closed on what came
// after their release, each refusal after a positive control on the same
// resource: SFTP (refused at the request, no session), host_cert_required
// (the server refuses the session start: Access denied, no session), an
// ssh_ca credential (the session ends as error) and a postgres resource
// (the channel is refused, no session). No refusal text carries a
// credential, and the gateways keep serving.
//
// These kinds arrived in 1.0.0, so the test runs only against a 0.x
// baseline. When a release adds new kinds, list them here and move the
// baseline check to that release.
func TestCompatNewKindsFailClosed(t *testing.T) {
	if !strings.HasPrefix(release, "0.") {
		t.Skipf("COMPAT_FROM v%s already serves sftp, host_cert_required, ssh_ca and postgres", release)
	}
	begin(t)
	cfg := &sshv1.Config{Host: "target", Port: 2222, Login: "werbot"}
	res := addResource(t, kinds, "ssh", cfg, "password", []byte(targetPassword))
	requireExec(t, kinds, "id")

	sftpRefused(t, res)
	hostCertRefused(t, res, cfg)
	sshCARefused(t, res)
	postgresRefused(t)
}

// sftpRefused: the subsystem request fails on both gateways and opens no session.
func sftpRefused(t *testing.T, res uuid.UUID) {
	t.Helper()
	before := sessionCount(t, res)
	for gw := range gatewayPorts {
		sess, err := via(t, gw, "alice+"+kinds).NewSession()
		require.NoError(t, err)
		err = sess.RequestSubsystem("sftp")
		_ = sess.Close()
		require.EqualError(t, err, "ssh: subsystem request failed", "sftp via %s", gw)
	}
	assert.Equal(t, before, sessionCount(t, res), "no sftp session")
	requireExec(t, kinds, "id")
}

// hostCertRefused: with host_cert_required the server refuses the session
// start to instances without the ssh-hostcert capability; the client reads
// Access denied, no session is stored and the server logs the reason.
func hostCertRefused(t *testing.T, res uuid.UUID, cfg *sshv1.Config) {
	t.Helper()
	ctx := t.Context()
	gws, err := st.Edge.Gateways.ListGateways(ctx, connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	for _, g := range gws.Msg.GetGateways() {
		for _, in := range g.GetInstances() {
			require.NotContains(t, in.GetConnectors(), "ssh-hostcert", "instance %s reports host certificate checks", in.GetHostname())
		}
	}
	updateSSH(t, res, &sshv1.Config{Host: cfg.GetHost(), Port: cfg.GetPort(), Login: cfg.GetLogin(), HostCertRequired: true})
	before := sessionCount(t, res)
	for gw := range gatewayPorts {
		out, code := cluster.Exec(t, via(t, gw, "alice+"+kinds), "id")
		require.Equal(t, 1, code, "exit code via %s", gw)
		require.Equal(t, "Access denied", strings.TrimSpace(out), "answer via %s", gw)
	}
	assert.Equal(t, before, sessionCount(t, res), "no session on host_cert_required")
	logs, err := st.Compose(ctx, "logs", "--no-color", "server1", "server2")
	require.NoError(t, err)
	assert.True(t, strings.Contains(logs, hostCertError), "a server logs the refused session start")
	updateSSH(t, res, cfg)
	requireExec(t, kinds, "id")
}

// sshCARefused: an N-1 gateway has no ssh_ca support, so the session
// starts without a usable credential and ends as error; the client reads
// the connection failure, never the earlier password.
func sshCARefused(t *testing.T, res uuid.UUID) {
	t.Helper()
	setCredential(t, res, "ssh_ca", nil)
	for gw := range gatewayPorts {
		out, code := cluster.Exec(t, via(t, gw, "alice+"+kinds), "id")
		require.NotZero(t, code, "exit code via %s", gw)
		if strings.Contains(out, targetPassword) {
			t.Fatalf("the answer via %s carries a credential", gw)
		}
		require.Equal(t, "Connection to "+kinds+" failed", strings.TrimSpace(out), "answer via %s", gw)
		id, _, instance := st.LastSession(t, res)
		require.Equal(t, gw, instance, "gateway instance of session %s", id)
		st.WaitEnded(t, id, "error", reportWait)
	}
	setCredential(t, res, "password", []byte(targetPassword))
	requireExec(t, kinds, "id")
}

// postgresRefused: a postgres resource reaches both gateways in the
// snapshot; its channel is refused, no session is stored, the refusal
// carries no credential and target still answers.
func postgresRefused(t *testing.T) {
	t.Helper()
	const name = "compat-pg"
	cfg := &postgresv1.Config{Host: "postgres", Port: 5432, Database: "werbot", Sslmode: "disable", Username: "werbot"}
	pg := addResource(t, name, "postgres", cfg, "password", []byte(pgPassword))
	syncSnapshot(t)
	for gw := range gatewayPorts {
		_, err := via(t, gw, "alice+"+name).Dial("tcp", "postgres:5432")
		var refused *gossh.OpenChannelError
		require.ErrorAs(t, err, &refused, "postgres channel via %s", gw)
		if strings.Contains(refused.Message, pgPassword) {
			t.Fatalf("the refusal via %s carries the credential", gw)
		}
		require.Equal(t, gossh.Prohibited, refused.Reason, "the gateway refused the channel via %s", gw)
	}
	assert.Zero(t, sessionCount(t, pg), "no postgres session")
	requireExec(t, target, "id")
}

// updateSSH replaces the config of the ssh resource res (name kinds).
func updateSSH(t *testing.T, res uuid.UUID, cfg *sshv1.Config) {
	t.Helper()
	a, err := anypb.New(cfg)
	require.NoError(t, err)
	_, err = st.Edge.Resources.UpdateResource(context.Background(), connect.NewRequest(&werbotv1.UpdateResourceRequest{
		Id: res.String(), Name: kinds, Config: a,
	}))
	require.NoError(t, err)
}
