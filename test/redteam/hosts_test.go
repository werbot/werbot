//go:build redteam

package redteam

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver"
)

// revokedWithin bounds a host revocation reaching the gateways (13 §11, K3 §3.7).
const revokedWithin = 5 * time.Second

// TestRedteam11HostWithoutPasswords (13 §1, §11): a person logs in to an
// enrolled host with a certificate of the target CA that names the
// session, the resource holds no password or key, and an agent logs in as
// the resource's agent login.
func TestRedteam11HostWithoutPasswords(t *testing.T) {
	p := phase3(t)
	id := p.Resources[hostWeb]
	requireHostWeb(t)
	sid, _, _ := st.LastSession(t, id)
	session, ca := lastLogin(t, "hosttarget", "alice")
	assert.Equal(t, sid.String(), session, "the certificate's key id names the session")
	assert.Equal(t, targetCA(t), ca, "the target CA signed the certificate")

	// enroll --register seals an empty value for ssh_ca (credential.Service.Set
	// with nil): no reference, no ciphertext or one as long as a sealed empty value
	rows, err := st.DB.Query(context.Background(), `SELECT kind, ref IS NULL AND coalesce(octet_length(ciphertext), $2) = $2
		FROM credential WHERE resource_id = $1`, id, sealedEmpty(t))
	require.NoError(t, err)
	type credential struct {
		Kind    string
		NoValue bool
	}
	var creds []credential
	for rows.Next() {
		var c credential
		require.NoError(t, rows.Scan(&c.Kind, &c.NoValue))
		creds = append(creds, c)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []credential{{"ssh_ca", true}}, creds, "one ssh_ca credential without a value")

	a := st.StartAgent(t, home, "rt-host", "redteam")
	out, err := a.Exec(t.Context(), mcpserver.ExecInput{Resource: hostWeb, Command: "id -un"})
	require.NoError(t, err)
	require.Equal(t, "ok", out.Status, out.Message)
	assert.Equal(t, "agent\n", out.Stdout, "the agent logs in as the agent login")
	agentSession, _, _ := st.LastSession(t, id)
	session, ca = lastLogin(t, "hosttarget", "agent")
	assert.Equal(t, agentSession.String(), session, "the agent's certificate names its session")
	assert.Equal(t, targetCA(t), ca)
}

// TestRedteam11UserCertRejectedByHost (13 §11): a person's user
// certificate (user CA) does not log in to an enrolled host, which trusts
// only the target CA.
func TestRedteam11UserCertRejectedByHost(t *testing.T) {
	phase3(t)
	requireHostWeb(t)
	logins := strings.Count(hostLog(t, "hosttarget"), "Accepted publickey")
	key, cert := userCert(t)
	for src, dst := range map[string]string{key: "/tmp/user_key", cert: "/tmp/user_key-cert.pub"} {
		out, code := composeRun(t, "cp", src, "hosttarget2:"+dst)
		require.Zero(t, code, out)
	}
	out, code := composeRun(t, "exec", "-T", "hosttarget2", "chmod", "600", "/tmp/user_key")
	require.Zero(t, code, out)

	// from hosttarget2, a host on the same network: the harness never dials a host
	out, code = composeRun(t, "exec", "-T", "hosttarget2", "ssh", "-v", "-i", "/tmp/user_key", "-o", "CertificateFile=/tmp/user_key-cert.pub",
		"-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
		"alice@hosttarget", "true")
	require.NotZero(t, code, out)
	assert.Regexp(t, `Offering public key: \S+ ED25519-CERT `, out, "the user certificate was offered")
	assert.Contains(t, out, "Permission denied (publickey")
	assert.Equal(t, logins, strings.Count(hostLog(t, "hosttarget"), "Accepted publickey"), "sshd accepted no login")
}

// TestRedteam11BareHostKeyRejected (13 §11): a host_cert_required resource
// whose host offers a bare host key is refused as a host key mismatch;
// the session ends with an error before any login and no key is pinned.
func TestRedteam11BareHostKeyRejected(t *testing.T) {
	p := phase3(t)
	id := p.Resources[hostBare]
	requireHostWeb(t)
	want := "SSH host key mismatch for " + hostBare
	var (
		out  string
		code int
	)
	require.True(t, within(hostSettle, func() bool {
		out, code = aliceExec(t, hostBare, "id -un")
		return strings.Contains(out, want)
	}), "refused as a host key mismatch: %q", out)
	assert.Equal(t, 1, code)

	var sessions, ran int
	assert.True(t, within(hostSettle, func() bool {
		require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT count(*), count(*) FILTER (WHERE ended_at IS NULL OR end_reason <> 'error')
			FROM session WHERE resource_id = $1`, id).Scan(&sessions, &ran))
		return sessions > 0 && ran == 0
	}), "every session of %s ended with error (%d sessions, %d others)", hostBare, sessions, ran)
	var pinned int
	require.NoError(t, st.DB.QueryRow(context.Background(), "SELECT count(*) FROM resource_host_key WHERE resource_id = $1", id).Scan(&pinned))
	assert.Zero(t, pinned, "no host key is pinned")
	if strings.Contains(hostLog(t, "hosttarget2"), "Accepted publickey") {
		t.Error("the bare host accepted a login")
	}
	if !within(hostSettle, func() bool { return strings.Contains(hostLog(t, "gw1", "gw2"), "expected a host certificate") }) {
		t.Error("no gateway logged the refusal of the bare host key")
	}
}

// TestRedteam11RevokedHostRejected (13 §11): a revoked host is refused
// within revokedWithin and can no longer renew its certificate. It is the
// last scenario on host-web: a revoked host key never enrolls again
// (inventory.ErrHostRevoked), so host-web stays revoked for the process.
func TestRedteam11RevokedHostRejected(t *testing.T) {
	p := phase3(t)
	requireHostWeb(t)
	_, err := st.Edge.Hosts.RevokeHost(context.Background(), connect.NewRequest(&werbotv1.HostServiceRevokeHostRequest{
		Id: st.HostOf(t, p.Resources[hostWeb]).GetId()}))
	require.NoError(t, err)
	revoked := time.Now()
	want := "SSH host key mismatch for " + hostWeb
	var at time.Duration // when the exec that saw the refusal started
	refused := within(revokedWithin, func() bool {
		at = time.Since(revoked)
		out, _ := aliceExec(t, hostWeb, "id -un")
		return strings.Contains(out, want)
	})
	require.True(t, refused && at <= revokedWithin, "the revoked host is refused within %s (exec started %s after)", revokedWithin, at)

	out, code := composeRun(t, "exec", "-T", "hosttarget", "werbot", "host", "renew")
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, "host revoked")
}
