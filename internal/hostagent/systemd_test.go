package hostagent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSystemdUnits(t *testing.T) {
	svc := serviceUnit("/usr/bin/werbot")
	for _, want := range []string{"Description=Werbot host certificate renewal", "After=network-online.target",
		"Wants=network-online.target", "Type=oneshot", "ExecStart=/usr/bin/werbot host renew"} {
		assert.Contains(t, svc, want)
	}
	for _, want := range []string{"OnCalendar=daily", "RandomizedDelaySec=1h", "Persistent=true", "WantedBy=timers.target"} {
		assert.Contains(t, timerUnit(), want)
	}

	a := newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	assert.Equal(t, serviceUnit("/usr/bin/werbot"), a.file(t, UnitDir+"/werbot-host-renew.service"))
	assert.Equal(t, timerUnit(), a.file(t, UnitDir+"/werbot-host-renew.timer"))
}

func TestEnrollNoRestartNoSystemd(t *testing.T) {
	a := newAgent(t)
	require.NoError(t, os.RemoveAll(filepath.Join(a.root, "run/systemd/system"))) // no systemd
	require.NoError(t, a.enroll(t, EnrollOptions{NoRestart: true}))
	assert.NotContains(t, a.run.calls, reloadSSHD)
	assert.NotContains(t, a.run.calls, "systemctl daemon-reload")
	assert.Contains(t, a.out.String(), "reload sshd to apply")
	assert.Contains(t, a.out.String(), `systemd not found; run "werbot host renew" daily`)
	assert.Empty(t, a.file(t, UnitDir+"/werbot-host-renew.timer"))

	// systemctl is installed (Debian 13 openssh-server pulls in systemd),
	// but systemd is not PID 1, as in a container.
	a = newAgent(t)
	require.NoError(t, os.RemoveAll(filepath.Join(a.root, "run/systemd/system")))
	a.run.then("systemctl daemon-reload", reply{out: "System has not been booted with systemd as init system (PID 1). Can't operate.", err: errExit})
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	assert.NotContains(t, a.run.calls, "systemctl daemon-reload")
	assert.Contains(t, a.out.String(), `systemd not found; run "werbot host renew" daily`)
	assert.Empty(t, a.file(t, UnitDir+"/werbot-host-renew.service"))
	assert.Empty(t, a.file(t, UnitDir+"/werbot-host-renew.timer"))
}

func TestEnrollReloadFallback(t *testing.T) {
	a := newAgent(t)
	a.run.then(reloadSSHD, reply{out: "Unit sshd.service not found.", err: errExit})
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	assert.Contains(t, a.run.calls, "systemctl reload ssh")

	a = newAgent(t)
	a.run.then(reloadSSHD, reply{err: errExit})
	a.run.then("systemctl reload ssh", reply{out: "Unit ssh.service not found.", err: errExit})
	require.EqualError(t, a.enroll(t, EnrollOptions{}), "reload sshd: Unit ssh.service not found.")
	assert.Equal(t, IncludeLine+"\n"+origConfig, a.file(t, DefaultSSHDConfig), "the valid config stays")
	for _, c := range a.run.calls {
		assert.NotContains(t, c, "restart")
	}
}
