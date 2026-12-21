//go:build install

package install

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestInstallRemove: removing the package stops and disables the gateway, takes away the binaries and the unit
// and leaves what the package does not own: the settings, the identity and state of the gateway and the user
// werbot (apt on Debian, dnf on Rocky). The unit passes systemd-analyze verify while the package is in.
func TestInstallRemove(t *testing.T) {
	t.Parallel()
	for _, d := range []distro{debian, rocky} {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			s := needStand(t)
			host := "remove-" + d.name
			p := s.newPool(t, host)
			m := s.newMachine(t, d, host)
			out, code, _ := m.install(s, "--token", p.token)
			require.Zero(t, code, out)
			s.waitOnline(t, p.id, host, m.version())
			_, code = m.run("systemd-analyze verify /usr/lib/systemd/system/werbot-gateway.service")
			assert.Zero(t, code, "the unit is valid")

			remove := map[string]string{"deb": "DEBIAN_FRONTEND=noninteractive apt-get remove -y werbot", "rpm": "dnf -y remove werbot"}[d.family]
			m.sh(remove)
			for _, gone := range []string{"/usr/bin/werbot", "/usr/bin/werbot-server", "/usr/lib/systemd/system/werbot-gateway.service"} {
				_, code := m.run("test -e " + gone)
				assert.NotZero(t, code, "%s is still there", gone)
			}
			assert.NotEqual(t, "enabled", m.out("systemctl is-enabled werbot-gateway"))
			assert.NotEqual(t, "active", m.out("systemctl is-active werbot-gateway"))
			for _, kept := range []string{envFile, "/var/lib/werbot/gateway/gateway.json"} {
				_, code := m.run("test -s " + kept)
				assert.Zero(t, code, "%s is gone: the package does not own it", kept)
			}
			_, code = m.run("getent passwd werbot")
			assert.Zero(t, code, "the user werbot stays")
		})
	}
}
