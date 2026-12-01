//go:build sshd

package sshd_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/test/cluster"
)

const (
	// clientKey is alice's stand key inside the target container: sftp and
	// scp run there against gw1's SSH front (nginx :2201).
	clientKey = "/tmp/werbot-client-key"
	upload    = "/home/alice/upload"
	src       = "/tmp/werbot-src" // 1 MiB of random bytes, the client's file
	srcSize   = 1 << 20
)

// sftpSteps runs the SFTP and SCP scenarios on the enrolled target tg of
// version (Ruling C19): the clients run in the target container with
// alice's key, so the target and the client share one file system.
func (h *harness) sftpSteps(t *testing.T, tg *target, version string) {
	t.Helper()
	dockerOK(t, "cp", h.st.KeyFile, tg.c+":"+clientKey)
	dockerOK(t, "exec", tg.c, "sh", "-c", fmt.Sprintf("chmod 600 %s && install -d -o alice -g alice %s && head -c %d /dev/urandom > %s",
		clientKey, upload, srcSize, src))
	t.Cleanup(func() { _, _ = docker(t, "", "exec", tg.c, "rm", "-rf", clientKey, upload, src) })
	legacy := []string{"-O"} // scp over scp -t; OpenSSH 8 has no -O and speaks it by default
	if version == "openssh8" {
		legacy = nil
	}
	step(t, "sftp_server", func(t *testing.T) { dockerOK(t, "exec", tg.c, "test", "-x", "/usr/lib/openssh/sftp-server") })
	step(t, "sftp_put_get", func(t *testing.T) { h.sftpPutGet(t, tg) })
	if version != "openssh8" {
		step(t, "scp_sftp", func(t *testing.T) { h.scpCopy(t, tg, "scp-sftp", nil, "internal:sftp") })
	}
	step(t, "scp_legacy", func(t *testing.T) { h.scpCopy(t, tg, "scp-legacy", legacy, "scp -t") })
	step(t, "sftp_only_rule", func(t *testing.T) { h.sftpOnlyRule(t, tg, legacy) })
	step(t, "sftp_symlink_outside", func(t *testing.T) { h.sftpSymlinkOutside(t, tg) })
	if version == "openssh10" {
		step(t, "sftp_remove_approval", func(t *testing.T) { h.sftpRemoveApproval(t, tg) })
	}
}

// clientOpts are the ssh options of sftp and scp towards gw1 as alice.
var clientOpts = []string{"-i", clientKey, "-P", "2201", "-o", "ConnectTimeout=10", "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
	"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR"}

// login is alice's gateway login on tg at nginx.
func login(tg *target) string { return "alice+" + tg.name + "@" + cluster.IPNginx }

// clientTimeout bounds each sftp and scp run in seconds: a hung or held
// operation fails the step instead of the test timeout.
const clientTimeout = "60"

// sftpArgs is the docker command of sftp -b - (the batch on stdin) in the container of tg.
func sftpArgs(tg *target) []string {
	return append(append([]string{"exec", "-i", tg.c, "timeout", clientTimeout, "sftp"}, clientOpts...), "-b", "-", login(tg))
}

// scp copies the client file src to dst on tg with the extra flags.
func scp(t *testing.T, tg *target, flags []string, dst string) (string, int) {
	t.Helper()
	args := append(append(append([]string{"exec", tg.c, "timeout", clientTimeout, "scp"}, flags...), clientOpts...), src, login(tg)+":"+dst)
	return docker(t, "", args...)
}

// absent fails the test when path exists in the container of tg.
func absent(t *testing.T, tg *target, path string) {
	t.Helper()
	_, code := docker(t, "", "exec", tg.c, "test", "-e", path)
	require.NotZero(t, code, "%s was created", path)
}

// removeFiles removes paths in the container of tg when the test ends.
func removeFiles(t *testing.T, tg *target, paths ...string) {
	t.Cleanup(func() { _, _ = docker(t, "", append([]string{"exec", tg.c, "rm", "-rf"}, paths...)...) })
}

// sftpPutGet: a put and a get through the gateway are byte-exact, and the
// session's querylog has the open of each direction with the file's sha256.
func (h *harness) sftpPutGet(t *testing.T, tg *target) {
	back := "/tmp/werbot-back"
	removeFiles(t, tg, upload+"/f", back)
	out, code := docker(t, fmt.Sprintf("put %s upload/f\nget upload/f %s\n", src, back), sftpArgs(tg)...)
	require.Zero(t, code, out)
	sums := strings.Fields(dockerOK(t, "exec", tg.c, "sha256sum", src, upload+"/f", back))
	sum := sums[0]
	require.Equal(t, []string{sum, sum}, []string{sums[2], sums[4]}, "byte-exact through the gateway")

	lines := h.querylog(t, h.sftpSession(t, tg))
	for _, class := range []string{"write", "read"} {
		require.True(t, slices.ContainsFunc(lines, func(l fileLine) bool {
			return l.Kind == "file" && l.Command == "open "+upload+"/f" && slices.Contains(l.Classes, class) &&
				l.Bytes == srcSize && l.SHA256 == sum && l.Decision == "allow"
		}), "no %s open of %s/f with its sha256 in the querylog: %+v", class, upload, lines)
	}
}

// scpCopy: scp with flags copies the client file into ~/upload through a
// session whose command starts with command.
func (h *harness) scpCopy(t *testing.T, tg *target, name string, flags []string, command string) {
	removeFiles(t, tg, upload+"/"+name)
	out, code := scp(t, tg, flags, "upload/"+name)
	require.Zero(t, code, out)
	dockerOK(t, "exec", tg.c, "cmp", src, upload+"/"+name)
	_, got := h.newestSession(t, tg)
	require.True(t, strings.HasPrefix(got, command), "session command %q, want prefix %q", got, command)
}

// sftpOnlyRule: under "only ~/upload/** for writes" an sftp put and a
// legacy scp outside ~/upload are refused and create nothing; a put inside
// still works.
func (h *harness) sftpOnlyRule(t *testing.T, tg *target, legacy []string) {
	h.onlyUpload(t, tg)
	removeFiles(t, tg, upload+"/in", "/tmp/f")
	out, code := docker(t, fmt.Sprintf("put %s /tmp/f\n", src), sftpArgs(tg)...)
	require.NotZero(t, code, out)
	require.Contains(t, out, "Permission denied")
	absent(t, tg, "/tmp/f")
	out, code = scp(t, tg, legacy, "/tmp/f")
	require.NotZero(t, code, out)
	absent(t, tg, "/tmp/f")
	out, code = docker(t, fmt.Sprintf("put %s upload/in\n", src), sftpArgs(tg)...)
	require.Zero(t, code, out)
}

// sftpSymlinkOutside: a put through a link in ~/upload to a directory
// outside it is decided on the link's target and refused by this step's
// rule (a rule of the step before may still linger on gw1).
func (h *harness) sftpSymlinkOutside(t *testing.T, tg *target) {
	outside := "/home/alice/outside"
	removeFiles(t, tg, outside, upload+"/out")
	dockerOK(t, "exec", tg.c, "sh", "-c", fmt.Sprintf("install -d -o alice -g alice %[1]s && ln -s %[1]s %[2]s/out", outside, upload))
	rule := h.onlyUpload(t, tg)
	out, code := docker(t, fmt.Sprintf("put %s upload/out/f\n", src), sftpArgs(tg)...)
	require.NotZero(t, code, out)
	require.Contains(t, out, "Permission denied")
	absent(t, tg, outside+"/f")
	lines := h.querylog(t, h.sftpSession(t, tg))
	require.True(t, slices.ContainsFunc(lines, func(l fileLine) bool {
		return l.Kind == "file" && l.Command == "open "+outside+"/f" && l.Decision == "deny" && slices.Contains(l.PolicyIDs, "path:"+rule)
	}), "no deny of the link's target by this step's rule in the querylog: %+v", lines)
}

// sftpRemoveApproval: under an approval rule for destructive commands an
// sftp rm waits for an admin's approval, then removes the file.
func (h *harness) sftpRemoveApproval(t *testing.T, tg *target) {
	victim := upload + "/victim"
	removeFiles(t, tg, victim)
	dockerOK(t, "exec", tg.c, "touch", victim)
	h.commandRule(t, tg, "sftp-approve-remove", "approval", "destructive")
	h.awaitRules(t, tg)
	bob := h.st.AddMember(t, "sftp-approver@example.com", werbotv1.Role_ROLE_ADMIN)

	type result struct {
		out  string
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() { out, code, err := run("rm upload/victim\n", sftpArgs(tg)...); done <- result{out, code, err} }()
	var id, command string
	await(t, "pending approval of the sftp rm", func() (string, bool) {
		err := h.st.DB.QueryRow(context.Background(), `SELECT id::text, command FROM approval
			WHERE kind = 'command' AND status = 'pending' AND resource_id = $1`, tg.resource).Scan(&id, &command)
		return fmt.Sprint(err), err == nil
	})
	require.Equal(t, "remove "+victim, command)
	dockerOK(t, "exec", tg.c, "test", "-e", victim) // nothing reached the target before the decision
	_, err := bob.AccessRequests.Approve(context.Background(), connect.NewRequest(&werbotv1.ApproveRequest{Id: id}))
	require.NoError(t, err)
	select {
	case r := <-done:
		require.NoError(t, r.err)
		require.Zero(t, r.code, r.out)
		require.Contains(t, r.out, "Waiting for approval "+id)
	case <-time.After(settle):
		t.Fatalf("sftp rm still waits %s after the approval", settle)
	}
	absent(t, tg, victim)
}
