//go:build install

package install

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

const answerWait = 60 * time.Second // the resource reaches the gateway, then the first login over the relay works

// hostEnroll lets one --with-host install run at a time: the tests are about the machines, not about
// several first host enrollments of one organization at once.
var hostEnroll sync.Mutex

// hostSetup starts a machine of d called host (the name of its resource) with the user alice and makes a
// pool and a host token for it.
func (s *stand) hostSetup(t *testing.T, d distro, host string) (m *machine, p pool, hostToken string) {
	t.Helper()
	p = s.newPool(t, host)
	hostToken = s.hostToken(t, host)
	m = s.newMachine(t, d, host)
	m.sh(`useradd -m -s /bin/sh alice && usermod -p '*' alice`)
	return m, p, hostToken
}

// hostInstall runs the script with --with-host, one at a time, and returns its output, when it started and
// how long it took.
func (s *stand) hostInstall(t *testing.T, m *machine, p pool, hostToken string) (out string, start time.Time, took time.Duration) {
	t.Helper()
	hostEnroll.Lock()
	defer hostEnroll.Unlock()
	start = time.Now()
	out, code, took := m.install(s, "--token", p.token, "--with-host", hostToken, "--host-login", "alice")
	require.Zero(t, code, out)
	assert.Contains(t, out, "Gateway connected.")
	return out, start, took
}

// hostMachine installs a gateway and the SSH host on a new machine of d: its own pool, user alice. It returns
// the pool, when the script started and how long it took.
func (s *stand) hostMachine(t *testing.T, d distro, host string) (p pool, start time.Time, took time.Duration) {
	t.Helper()
	m, p, hostToken := s.hostSetup(t, d, host)
	out, start, took := s.hostInstall(t, m, p, hostToken)
	assert.Contains(t, out, "SSH host ready: resource "+host+" (")
	return p, start, took
}

// requireHostResource requires the resource of the machine host: type ssh, in the pool, login alice, port
// 22 and a host certificate; and binds alice to it.
func (s *stand) requireHostResource(t *testing.T, host, poolID string) {
	t.Helper()
	ctx := context.Background()
	res, err := s.api.Resources.ListResources(ctx, connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	for _, r := range res.Msg.GetResources() {
		if r.GetName() != host {
			continue
		}
		var cfg sshv1.Config
		require.NoError(t, r.GetConfig().UnmarshalTo(&cfg))
		assert.Equal(t, "ssh", r.GetType())
		assert.Equal(t, poolID, r.GetGatewayId())
		assert.Equal(t, "alice", cfg.GetLogin())
		assert.EqualValues(t, 22, cfg.GetPort())
		assert.True(t, cfg.GetHostCertRequired(), "the host presents a certificate of the organization")
		assert.NotEmpty(t, cfg.GetHost())
		assert.NotContains(t, cfg.GetHost(), "localhost", "the machine is not registered as localhost (Ruling C8)")
		_, err = s.api.Access.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: s.aliceID, ResourceId: r.GetId()}))
		require.NoError(t, err)
		return
	}
	require.Failf(t, "no resource", "the machine %s has no resource, the organization has %v", host, s.resourceNames(t))
}

// resourceNames are the names of the resources of the organization.
func (s *stand) resourceNames(t testing.TB) (names []string) {
	t.Helper()
	res, err := s.api.Resources.ListResources(context.Background(), connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	require.NoError(t, err)
	for _, r := range res.Msg.GetResources() {
		names = append(names, r.GetName())
	}
	return names
}

// requireRelayOnly requires the pool to name a relay_url and no address of its own.
func (s *stand) requireRelayOnly(t *testing.T, poolID string) {
	t.Helper()
	g := s.pool(t, poolID)
	assert.True(t, g.GetRelay())
	assert.Equal(t, fmt.Sprintf("ws://127.0.0.1:%s/v1/ssh/%s", s.port, poolID), g.GetRelayUrl())
	assert.Empty(t, g.GetSshAddress(), "no ssh_address")
	assert.Empty(t, g.GetWsUrl(), "no ws_url")
}

// firstAnswer runs command on the resource with werbot ssh until it answers and returns the answer and the
// time since start. Only the relay can answer: the pool has no other address.
func (s *stand) firstAnswer(t *testing.T, home, resource string, start time.Time, command ...string) (string, time.Duration) {
	t.Helper()
	var out string
	within(t, answerWait, "werbot ssh "+resource+" answers", func() (err error) {
		out, err = s.werbotSSH(home, resource, command...)
		return err
	})
	return out, time.Since(start)
}

// TestInstallWithHostRelaySSH: one command makes a Debian machine a gateway and an SSH host; werbot ssh
// logs in to it as alice over the relay, the session is recorded as transport relay and the time from the
// start of the script to the first answer goes to the log (the base of TestTenMinutes of stage 52).
func TestInstallWithHostRelaySSH(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	home := s.login(t) // before the clock starts: a user is signed in when she copies the command
	p, start, took := s.hostMachine(t, debian, "relay-host")
	s.requireRelayOnly(t, p.id)
	s.requireHostResource(t, "relay-host", p.id)
	out, total := s.firstAnswer(t, home, "relay-host", start, "id")
	assert.Regexp(t, regexp.MustCompile(`uid=\d+\(alice\)`), out)
	t.Logf("TIME script %s, start of the script to the first answer over the relay %s", took, total)
	s.requireRelaySession(t, "relay-host")
}

// TestInstallTwoHosts: a second machine of the same organization with --with-host gets its own gateway and
// its own resource; both are reachable over the relay.
func TestInstallTwoHosts(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	home := s.login(t)
	for _, host := range []string{"host-a", "host-b"} {
		p, _, _ := s.hostMachine(t, debian, host)
		s.requireRelayOnly(t, p.id)
		s.requireHostResource(t, host, p.id)
	}
	for _, host := range []string{"host-a", "host-b"} {
		out, _ := s.firstAnswer(t, home, host, time.Now(), "hostname")
		assert.Equal(t, host, strings.TrimSpace(out), "the command ran on the machine of the resource")
		s.requireRelaySession(t, host)
	}
}

// TestInstallWithHostUbuntu: on Ubuntu 24.04 sshd starts on the first connection (ssh.socket), and /run/sshd
// is not there before: the script starts the service itself, adds the host, and werbot ssh logs in over the
// relay.
func TestInstallWithHostUbuntu(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	home := s.login(t)
	m, p, hostToken := s.hostSetup(t, ubuntu, "ubuntu-host")
	assert.Equal(t, "active", m.out("systemctl is-active ssh.socket"), "sshd waits for a connection")
	_, code := m.run("test -d /run/sshd")
	require.NotZero(t, code, "/run/sshd does not exist before the first connection")
	_, start, _ := s.hostInstall(t, m, p, hostToken)
	s.requireRelayOnly(t, p.id)
	s.requireHostResource(t, "ubuntu-host", p.id)
	out, total := s.firstAnswer(t, home, "ubuntu-host", start, "id")
	assert.Regexp(t, regexp.MustCompile(`uid=\d+\(alice\)`), out)
	t.Logf("TIME start of the script to the first answer over the relay %s", total)
	s.requireRelaySession(t, "ubuntu-host")
}

// TestInstallSameHostKey: a machine whose sshd host key is one that Werbot knows already is the same host:
// the script says so, and the resource of the first machine keeps its name; the second machine's gateway
// still joins its pool.
func TestInstallSameHostKey(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	a, pa, ta := s.hostSetup(t, debian, "key-a")
	b, pb, tb := s.hostSetup(t, debian, "key-b")
	keys := strings.TrimSpace(a.sh(`tar -C /etc/ssh -cf - ssh_host_ed25519_key ssh_host_ed25519_key.pub | base64 -w0`))
	b.sh("echo " + keys + " | base64 -d | tar -C /etc/ssh -xf - && systemctl restart ssh")
	out, _, _ := s.hostInstall(t, a, pa, ta)
	assert.Contains(t, out, "SSH host ready: resource key-a (")
	out, _, _ = s.hostInstall(t, b, pb, tb)
	assert.Contains(t, out, "SSH host ready: resource key-b (a host added before keeps its name).")
	s.requireHostResource(t, "key-a", pa.id)
	s.waitOnline(t, pb.id, "key-b", b.version())
	assert.NotContains(t, s.resourceNames(t), "key-b", "the known host key keeps the resource of the first machine")
}

// requireRelaySession requires a session of the resource that was recorded with the transport relay, within
// 10 s. The count is compared as a number: psql prints "0" for no row.
func (s *stand) requireRelaySession(t *testing.T, resource string) {
	t.Helper()
	within(t, 10*time.Second, "a session of "+resource+" came over the relay", func() error {
		got := s.psql(t, fmt.Sprintf(`SELECT count(*) FROM session s JOIN resource r ON r.id = s.resource_id WHERE r.name = '%s' AND s.transport = 'relay'`, resource))
		if n, err := strconv.Atoi(got); err != nil || n < 1 {
			return fmt.Errorf("count of relay sessions: %q", got)
		}
		return nil
	})
}
