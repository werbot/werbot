//go:build install

package install

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInstallKeepsSSHSession: a user who installs over SSH keeps the session. A second run of the script and
// a reinstall of the package (the path of an upgrade: stop, unpack, try-restart) restart the gateway and
// never sshd: its main process stays and the open session still runs its command.
func TestInstallKeepsSSHSession(t *testing.T) {
	t.Parallel()
	s := needStand(t)
	p := s.newPool(t, "ssh-session")
	m := s.newMachine(t, debian, "ssh-session")
	m.sh(`useradd -m -s /bin/sh alice && usermod -p '*' alice
		ssh-keygen -q -t ed25519 -N '' -f /root/id && install -d -o alice -m 700 /home/alice/.ssh &&
		install -o alice -m 600 /root/id.pub /home/alice/.ssh/authorized_keys`)
	out, code, _ := m.install(s, "--token", p.token)
	require.Zero(t, code, out)

	m.start(`ssh -i /root/id -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null alice@127.0.0.1 'echo $$ > /tmp/session.pid; exec sleep 600' >/dev/null 2>&1`)
	var session string
	within(t, unitWait, "the session of alice runs", func() error {
		out, code := m.run(`cat /tmp/session.pid 2>/dev/null; ps -o pid= -p "$(cat /tmp/session.pid 2>/dev/null)"`)
		session = strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
		if code != 0 || session == "" {
			return assert.AnError
		}
		return nil
	})
	sshd := func() string { return strings.TrimSpace(m.sh(`systemctl show ssh -p MainPID --value`)) }
	before := sshd()
	require.NotEqual(t, "0", before)
	gateway := strings.TrimSpace(m.sh(`systemctl show werbot-gateway -p MainPID --value`))

	next, _ := s.newToken(t, p.id)
	out, code, _ = m.install(s, "--token", next)
	require.Zero(t, code, out)
	m.sh(`DEBIAN_FRONTEND=noninteractive apt-get install --reinstall -y werbot`)
	within(t, unitWait, "the gateway is active again", func() error {
		if _, code := m.run("systemctl is-active --quiet werbot-gateway"); code != 0 {
			return assert.AnError
		}
		return nil
	})
	assert.NotEqual(t, gateway, strings.TrimSpace(m.sh(`systemctl show werbot-gateway -p MainPID --value`)), "the gateway was restarted")
	assert.Equal(t, before, sshd(), "sshd was not restarted")
	_, code = m.run("kill -0 " + session)
	assert.Zero(t, code, "the session of alice still runs")
}
