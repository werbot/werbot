//go:build sshd

// Package sshd_test runs werbot host enroll, per-session target certificates
// and host certificates against real OpenSSH 8, 9 and 10 servers on the
// cluster stand (make e2e-sshd).
package sshd_test

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/test/cluster"
)

// versions are the OpenSSH targets: base images pinned by digest (Ruling R8;
// multi-arch index digests, docker buildx imagetools inspect) and the
// prefix of ssh -V.
var versions = []struct{ name, base, prefix string }{
	{"openssh8", "ubuntu:22.04@sha256:b000e69a50ff940390233025e7a337fb8469b509e2334fa4d018ac30f3e18cdb", "OpenSSH_8."},
	{"openssh9", "debian:12-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e", "OpenSSH_9."},
	{"openssh10", "debian:13-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0", "OpenSSH_10."},
}

const (
	// apiURL is server1's API on the loopback of the network namespace the
	// sshd containers share with it (--server allows loopback http).
	apiURL = "http://127.0.0.1:8080"
	// principal is the compose service name of server1: the gateways reach
	// the sshd containers by it, so it is the resource host and the only
	// principal of the host certificate (Ruling T9-a).
	principal = "server1"
	// firstPort is the sshd port of the first version; each version takes
	// two (enrolled and bare), below the ephemeral range of server1.
	firstPort = 2022
)

var (
	enrolled = regexp.MustCompile(`Enrolled host (\S+)`)
	// accepted is sshd's log line of a target certificate login.
	accepted = regexp.MustCompile(`Accepted publickey for alice from \S+ port \d+ ssh2: ED25519-CERT SHA256:\S+ ID werbot:([0-9a-f-]{36}) \(serial \d+\) CA ED25519 (SHA256:\S+)`)
)

// TestSSHD runs the scenarios on each OpenSSH version in turn; a version
// revokes its host last, which frees the principal for the next one (O1).
func TestSSHD(t *testing.T) {
	if err := exec.Command("docker", "version").Run(); err != nil {
		t.Skipf("docker is not available: %v", err)
	}
	h := newHarness(t, upStand(t))
	for i, v := range versions {
		t.Run(v.name, func(t *testing.T) {
			buildImage(t, v.name, v.base)
			port := uint32(firstPort + 2*i) //nolint:gosec // a few versions
			tg := &target{name: "sshd-" + v.name, port: port, c: startSSHD(t, v.name, h.netns, h.bin, port)}
			tg.tokenID, tg.token = h.joinToken(t, tg.name)
			t.Cleanup(func() { h.revokeOnFailure(t, tg) })
			step(t, "version", func(t *testing.T) {
				out := dockerOK(t, "exec", tg.c, "ssh", "-V")
				require.True(t, strings.HasPrefix(out, v.prefix), "ssh -V: %s, want %s", out, v.prefix)
			})
			step(t, "preflight_conflict", func(t *testing.T) { h.preflightConflict(t, tg) })
			step(t, "enroll", func(t *testing.T) { h.enroll(t, tg) })
			step(t, "connect", func(t *testing.T) { h.connect(t, tg) })
			h.sftpSteps(t, tg, v.name)
			step(t, "idempotent", func(t *testing.T) { h.idempotent(t, tg) })
			step(t, "user_cert_denied", func(t *testing.T) { h.userCertDenied(t, tg) })
			step(t, "principal_mismatch", func(t *testing.T) { h.principalMismatch(t, tg) })
			step(t, "bare_key", func(t *testing.T) { h.bareKey(t, tg, v.name) })
			if v.name == "openssh10" {
				step(t, "rotation", func(t *testing.T) { h.rotation(t, tg) })
			}
			step(t, "revoked", func(t *testing.T) { h.revoked(t, tg) })
		})
	}
}

// step runs a scenario; the next ones build on it, so a failure stops the version.
func step(t *testing.T, name string, f func(*testing.T)) {
	t.Helper()
	if !t.Run(name, f) {
		t.FailNow()
	}
}

// target is one enrolled sshd container and its resource.
type target struct {
	c, name        string // container, resource name
	port           uint32
	token, tokenID string // join token of this version
	host, resource string // ssh_host id, resource id
}

// hostEnroll runs werbot host enroll in the container of tg with the join
// token on stdin, for the principal server1, without reloading sshd.
func (h *harness) hostEnroll(t *testing.T, tg *target, args ...string) (string, int) {
	t.Helper()
	base := []string{"exec", "-i", tg.c, "werbot", "host", "enroll", "--server", apiURL, "--token-file", "-", "--principal", principal, "--no-restart"}
	return docker(t, tg.token, append(base, args...)...)
}

// preflightConflict: a config that already trusts another user CA is
// refused before any API call; the config stays byte for byte.
func (h *harness) preflightConflict(t *testing.T, tg *target) {
	sum := func() string { return dockerOK(t, "exec", tg.c, "sha256sum", "/tmp/c.conf") }
	dockerOK(t, "exec", tg.c, "sh", "-c", "cp /etc/ssh/sshd_config /tmp/c.conf && echo 'TrustedUserCAKeys /etc/ssh/other.pub' >> /tmp/c.conf")
	before := sum()
	out, code := h.hostEnroll(t, tg, "--sshd-config", "/tmp/c.conf")
	require.Equal(t, 1, code, out)
	require.Contains(t, out, "already sets TrustedUserCAKeys /etc/ssh/other.pub")
	require.Equal(t, before, sum())
	require.Zero(t, h.tokenUses(t, tg.tokenID), "no API call")
	_, code = docker(t, "", "exec", tg.c, "test", "-e", "/etc/ssh/werbot")
	require.NotZero(t, code, "nothing written")
}

// enroll: werbot host enroll --register writes the files; after a SIGHUP
// the registered resource points at this sshd's port and is bound to alice.
func (h *harness) enroll(t *testing.T, tg *target) {
	out, code := h.hostEnroll(t, tg, "--register", "--name", tg.name, "--login", "alice")
	require.Zero(t, code, out)
	m := enrolled.FindStringSubmatch(out)
	require.NotNil(t, m, out)
	tg.host = m[1]
	hup(t, tg.c)
	host := h.host(t, tg.host)
	require.Equal(t, []string{principal}, host.GetPrincipals())
	tg.resource = host.GetResourceId()
	require.NotEmpty(t, tg.resource, "registered")
	cfg := h.registered(t, tg.resource)
	require.Equal(t, principal, cfg.GetHost())
	require.Equal(t, uint32(22), cfg.GetPort())
	require.Equal(t, "alice", cfg.GetLogin())
	require.True(t, cfg.GetHostCertRequired(), "registered with the host certificate required")
	_, err := h.st.Edge.Resources.UpdateResource(context.Background(), connect.NewRequest(&werbotv1.UpdateResourceRequest{
		Id: tg.resource, Name: tg.name, Config: sshConfig(t, principal, tg.port)}))
	require.NoError(t, err)
	h.bind(t, tg.resource)
}

// connect: a command through the gateway logs in to sshd as the resource
// login with a target certificate that names the session and is signed by
// the organization's target CA.
func (h *harness) connect(t *testing.T, tg *target) {
	h.awaitLogin(t, tg, h.targetCA(t))
}

// awaitLogin waits until "id -un" through the gateway answers alice, then
// checks sshd's last certificate login: signed by the CA with fingerprint
// ca, key id werbot:<session id> of a session of the resource.
func (h *harness) awaitLogin(t *testing.T, tg *target, ca string) {
	t.Helper()
	await(t, fmt.Sprintf("id -un on %s", tg.name), func() (string, bool) {
		out := h.exec(tg.name, "id -un")
		return out, out == "alice\n"
	})
	logs := dockerOK(t, "logs", tg.c)
	all := accepted.FindAllStringSubmatch(logs, -1)
	require.NotEmpty(t, all, "no certificate login in the sshd log:\n%s", logs)
	last := all[len(all)-1]
	require.Equal(t, ca, last[2], "CA of the target certificate")
	var n int
	require.NoError(t, h.st.DB.QueryRow(context.Background(), "SELECT count(*) FROM session WHERE id = $1 AND resource_id = $2",
		last[1], tg.resource).Scan(&n))
	require.Equal(t, 1, n, "the key id names a session of %s", tg.name)
}

// idempotent: enrolling again keeps the host and its token use, and the
// Include line stays single.
func (h *harness) idempotent(t *testing.T, tg *target) {
	out, code := h.hostEnroll(t, tg, "--register", "--name", tg.name, "--login", "alice")
	require.Zero(t, code, out)
	require.Contains(t, out, "Enrolled host "+tg.host)
	hup(t, tg.c)
	n := dockerOK(t, "exec", tg.c, "grep", "-c", "^Include /etc/ssh/werbot/sshd_werbot.conf", "/etc/ssh/sshd_config")
	require.Equal(t, "1", strings.TrimSpace(n))
	require.Equal(t, int32(1), h.tokenUses(t, tg.tokenID))
	h.awaitLogin(t, tg, h.targetCA(t))
}

// userCertDenied: alice's user certificate (user CA, stage 9) does not log
// in to the enrolled sshd, which trusts only the target CA.
func (h *harness) userCertDenied(t *testing.T, tg *target) {
	key, cert := h.userCert(t)
	dockerOK(t, "cp", key, tg.c+":/tmp/user_key")
	dockerOK(t, "cp", cert, tg.c+":/tmp/user_key-cert.pub")
	dockerOK(t, "exec", tg.c, "chmod", "600", "/tmp/user_key")
	out, code := docker(t, "", "exec", tg.c, "ssh", "-v", "-i", "/tmp/user_key", "-o", "CertificateFile=/tmp/user_key-cert.pub",
		"-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
		"-p", fmt.Sprint(tg.port), "alice@127.0.0.1", "true")
	require.NotZero(t, code, out)
	require.Regexp(t, `Offering public key: \S+ ED25519-CERT `, out, "the user certificate was offered")
	require.Contains(t, out, "Permission denied (publickey")
}

// principalMismatch: a resource that names the sshd by an address the host
// certificate does not list is refused as a host key mismatch.
func (h *harness) principalMismatch(t *testing.T, tg *target) {
	name := tg.name + "-ip"
	h.addResource(t, name, cluster.IPServer1, tg.port)
	h.awaitMismatch(t, name)
}

// bareKey: a host_cert_required resource on an sshd without a host
// certificate is refused as a host key mismatch, and no key is pinned.
func (h *harness) bareKey(t *testing.T, tg *target, version string) {
	startSSHD(t, version, h.netns, h.bin, tg.port+1)
	name := tg.name + "-bare"
	id := h.addResource(t, name, principal, tg.port+1)
	h.awaitMismatch(t, name)
	var n int
	require.NoError(t, h.st.DB.QueryRow(context.Background(), "SELECT count(*) FROM resource_host_key WHERE resource_id = $1", id).Scan(&n))
	require.Zero(t, n, "no host key is pinned")
}

// rotation: commands keep working through a rotation of the host and target
// CAs; the renewal during the rotation installs both target keys, and after
// both finish sshd accepts certificates of the new target key.
func (h *harness) rotation(t *testing.T, tg *target) {
	ctx := context.Background()
	old := h.targetCA(t)
	for _, p := range []string{"host", "target"} {
		_, err := h.cas.StartRotation(ctx, connect.NewRequest(&werbotv1.StartRotationRequest{Purpose: p}))
		require.NoError(t, err, p)
	}
	nextHost := fingerprint(t, h.ca(t, "host").GetNextPublicKey())
	out, code := docker(t, "", "exec", tg.c, "werbot", "host", "renew")
	require.Zero(t, code, out)
	cert := dockerOK(t, "exec", tg.c, "ssh-keygen", "-L", "-f", "/etc/ssh/werbot/ssh_host_ed25519_key-cert.pub")
	require.Contains(t, cert, "Signing CA: ED25519 "+nextHost, "the next host CA signs the renewed certificate")
	hup(t, tg.c)
	cas := dockerOK(t, "exec", tg.c, "cat", "/etc/ssh/werbot/target_ca.pub")
	require.Len(t, strings.Split(strings.TrimSpace(cas), "\n"), 2, "both target CA keys:\n%s", cas)
	for _, p := range []string{"host", "target"} {
		require.Zero(t, h.ca(t, p).GetHostsPending(), p)
		res, err := h.cas.FinishRotation(ctx, connect.NewRequest(&werbotv1.FinishRotationRequest{Purpose: p}))
		require.NoError(t, err, p)
		require.Equal(t, int32(2), res.Msg.GetCa().GetGeneration(), p)
	}
	next := h.targetCA(t)
	require.NotEqual(t, old, next)
	h.awaitLogin(t, tg, next)
}

// revokeOnFailure revokes the host of a failed version, so the next version
// may enroll the same principal (O1); a passing version revoked it already.
func (h *harness) revokeOnFailure(t *testing.T, tg *target) {
	if !t.Failed() || tg.host == "" {
		return
	}
	_, err := h.hosts.RevokeHost(context.Background(), connect.NewRequest(&werbotv1.HostServiceRevokeHostRequest{Id: tg.host}))
	t.Logf("revoke host %s of the failed version: %v", tg.host, err)
}

// revoked: revoking the host refuses its certificate at the gateway, and
// the host can no longer renew.
func (h *harness) revoked(t *testing.T, tg *target) {
	_, err := h.hosts.RevokeHost(context.Background(), connect.NewRequest(&werbotv1.HostServiceRevokeHostRequest{Id: tg.host}))
	require.NoError(t, err)
	h.awaitMismatch(t, tg.name)
	out, code := docker(t, "", "exec", tg.c, "werbot", "host", "renew")
	require.Equal(t, 1, code, out)
	require.Contains(t, out, "host revoked")
}
