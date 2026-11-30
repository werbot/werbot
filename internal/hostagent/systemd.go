package hostagent

import (
	"context"
	"fmt"
	"os"
)

const (
	serviceFile = UnitDir + "/werbot-host-renew.service"
	timerFile   = UnitDir + "/werbot-host-renew.timer"
	// systemdRunDir exists only while systemd is PID 1.
	systemdRunDir = "/run/systemd/system"
)

// serviceUnit is the oneshot unit that runs werbot host renew.
func serviceUnit(exe string) string {
	return "[Unit]\nDescription=Werbot host certificate renewal\nAfter=network-online.target\nWants=network-online.target\n\n" +
		"[Service]\nType=oneshot\nExecStart=" + exe + " host renew\n"
}

// timerUnit runs the renewal daily, spread over an hour, and catches up
// after downtime.
func timerUnit() string {
	return "[Unit]\nDescription=Daily Werbot host certificate renewal\n\n" +
		"[Timer]\nOnCalendar=daily\nRandomizedDelaySec=1h\nPersistent=true\n\n" +
		"[Install]\nWantedBy=timers.target\n"
}

// installTimer installs and starts the daily renewal timer; without
// systemd running it prints how to renew instead. systemd runs when
// /run/systemd/system exists, the sd_booted(3) test: an installed systemctl
// is not enough (containers ship systemd without running it as PID 1).
func installTimer(ctx context.Context, env Env) error {
	if fi, err := os.Stat(env.path(systemdRunDir)); err != nil || !fi.IsDir() {
		fmt.Fprintln(env.out(), `systemd not found; run "werbot host renew" daily`)
		return nil
	}
	exe, err := env.executable()
	if err != nil {
		return err
	}
	units := []file{{env.path(serviceFile), []byte(serviceUnit(exe)), 0o644}, {env.path(timerFile), []byte(timerUnit()), 0o644}}
	if err := write("", units, false); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", "werbot-host-renew.timer"}} {
		if out, err := env.run(ctx, "systemctl", args...); err != nil {
			return fmt.Errorf("systemctl %s: %s", args[0], output(out, err))
		}
	}
	return nil
}
