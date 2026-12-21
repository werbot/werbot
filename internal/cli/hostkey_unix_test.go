//go:build unix

package cli

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// Two servers have a resource called db, each with its own gateway key. The
// block of one server accepts its own key and refuses the other's, also when an
// option above the blocks gives both one known_hosts file: ssh takes the first
// value it finds. The servers differ in the host or only in the port.
func TestServersShareNoHostKey(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh is not in PATH")
	}
	for name, urls := range map[string][2]string{
		"hosts":        {"https://staging.example.com", "https://prod.example.com"},
		"ports":        {"http://localhost:8080", "http://localhost:8090"},
		"default port": {"https://prod.example.com", "https://prod.example.com:8443"},
		"IPv6":         {"https://[::1]", "http://[::1]:8080"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			var pools [2]*relayedPool
			var blocks [2]string
			var known []byte
			for i, server := range urls {
				pools[i] = startRelayedPool(t, h)
				dir := filepath.Join(t.TempDir(), "profile")
				require.NoError(t, os.CopyFS(dir, os.DirFS(h.dir)))
				require.NoError(t, os.Chmod(filepath.Join(dir, "id_ed25519"), 0o600)) // CopyFS widens it
				rs := []*werbotv1.AccessibleResource{pools[i].resource("db", "ssh")}
				srv, err := newSSHServer(server)
				require.NoError(t, err)
				blocks[i] = sshConfig(dir, srv, profileOn(server), rs)
				require.NoError(t, writeKnownHosts(io.Discard, filepath.Join(dir, "known_hosts"), profileOn(server), rs))
				raw, err := os.ReadFile(filepath.Join(dir, "known_hosts")) //nolint:gosec // test temp dir
				require.NoError(t, err)
				known = append(known, raw...)
			}
			shared := filepath.Join(t.TempDir(), "known_hosts")
			require.NoError(t, os.WriteFile(shared, known, 0o600)) //nolint:gosec // test temp dir
			for files, above := range map[string]string{
				"own files": "",
				"one file":  "Host *\n  UserKnownHostsFile " + shared + "\n",
			} {
				t.Run(files, func(t *testing.T) {
					for i, server := range urls {
						cfg := filepath.Join(t.TempDir(), "config")
						require.NoError(t, os.WriteFile(cfg, []byte(above+blocks[i]), 0o600))
						out, err := sshStraight(t, cfg, server, pools[i].gateway)
						require.NoError(t, err, out)
						assert.Equal(t, "relayed\n", out)
						out, err = sshStraight(t, cfg, server, pools[1-i].gateway)
						require.Error(t, err, "%s accepted the host key of %s", server, urls[1-i])
						assert.Contains(t, out, "Host key verification failed")
					}
				})
			}
		})
	}
}

const acceptNew = "Host *\n  StrictHostKeyChecking accept-new\n"

// A block never asks and never learns a key: a resource without a line in
// known_hosts is refused like a wrong key. An option of the user for all hosts
// below the block does not change it. One above the block wins over it, as ssh
// takes the first value: accept-new still refuses a wrong key.
func TestSSHConfigNeverAsks(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh is not in PATH")
	}
	h := newHarness(t)
	right, wrong := startRelayedPool(t, h), startRelayedPool(t, h)
	rs := []*werbotv1.AccessibleResource{right.resource("db", "ssh")}
	block := sshConfig(h.dir, testServer, testProfile, rs)
	known := filepath.Join(h.dir, "known_hosts")
	for name, tc := range map[string]struct {
		config  string
		missing bool // a missing line is refused too
	}{
		"block alone":      {block, true},
		"accept-new below": {block + acceptNew, true},
		"accept-new above": {acceptNew + block, false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.WriteFile(cfg, []byte(tc.config), 0o600))
			require.NoError(t, writeKnownHosts(io.Discard, known, testProfile, rs))
			out, err := sshStraight(t, cfg, testProfile.Server, right.gateway)
			require.NoError(t, err, out)
			out, err = sshStraight(t, cfg, testProfile.Server, wrong.gateway)
			require.Error(t, err, "a wrong key")
			assert.Contains(t, out, "Host key verification failed")
			if !tc.missing {
				return
			}
			require.NoError(t, os.WriteFile(known, nil, 0o600))
			out, err = sshStraight(t, cfg, testProfile.Server, right.gateway)
			require.Error(t, err, "a missing line")
			assert.Contains(t, out, "Host key verification failed")
			raw, err := os.ReadFile(known) //nolint:gosec // test temp dir
			require.NoError(t, err)
			assert.Empty(t, raw, "no key was learned")
		})
	}
}

// sshStraight runs a command through the block of db on server in cfg, at the
// gateway instead of its ProxyCommand. Every question of ssh is answered with
// yes, so a refusal was no question.
func sshStraight(t *testing.T, cfg, server, gateway string) (string, error) {
	t.Helper()
	srv, err := newSSHServer(server)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(gateway)
	require.NoError(t, err)
	yes := filepath.Join(t.TempDir(), "yes")
	require.NoError(t, os.WriteFile(yes, []byte("#!/bin/sh\necho yes\n"), 0o700))                                                          //nolint:gosec // test stub
	c := exec.CommandContext(t.Context(), "ssh", "-F", cfg, "-o", "LogLevel=ERROR", "-o", "IdentityAgent=none", "-o", "ProxyCommand=none", //nolint:gosec // test config and loopback host
		"-o", "HostName="+host, "-p", port, srv.resourceHost("db"), "id")
	c.Env = append(os.Environ(), "SSH_ASKPASS="+yes, "SSH_ASKPASS_REQUIRE=force")
	out, err := c.CombinedOutput()
	return string(out), err
}
