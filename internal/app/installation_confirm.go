package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/system"
)

// installationCommand is werbot-server installation confirm: an operator says that the
// database and the address of this environment are those of the installation. It needs no
// server, and one that is held sees it (installation.wait).
func installationCommand(env cli.Env) *cobra.Command {
	var by, accept string
	confirm := &cobra.Command{
		Use: "confirm", Short: "Confirm that this database and this address are those of the installation", Args: cobra.NoArgs,
		Long: "Confirm that this database and this address are those of the installation.\n\n" +
			"Once the installation is set up, a server that finds another database or address than the confirmed one starts without sessions, mail, background jobs and deletions. " +
			"The command shows what has changed and what a confirmation sets off, and prints the command with the code that confirms exactly this change. " +
			"Do not confirm a copy beside the installation. Before a planned change run it in the new environment, and the next start does not stop.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(env.Getenv)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			pool, err := db.Open(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer pool.Close()
			text, err := confirmInstallation(ctx, marksOf(cfg, pool), by, accept, cmd.CommandPath())
			if _, perr := fmt.Fprint(env.Stdout, text); perr != nil {
				return perr
			}
			return err
		},
	}
	confirm.Flags().StringVar(&by, "by", "", "email of the instance admin who answers for it")
	confirm.Flags().StringVar(&accept, "accept", "", "the code that the command without it has printed")
	_ = confirm.MarkFlagRequired("by") // the flag exists
	cmd := &cobra.Command{Use: "installation", Short: "Commands for the installation as a whole", Args: cobra.NoArgs}
	cmd.AddCommand(confirm)
	return cmd
}

// confirmInstallation is the command: what it prints, and the error that ends it when
// nothing was confirmed.
func confirmInstallation(ctx context.Context, marks system.Installation, by, accept, command string) (string, error) {
	s, code, done, err := confirmMarks(ctx, marks, by, accept)
	if err != nil {
		return "", err
	}
	off := ""
	if marks.OutboundOff {
		off = "WERBOT_OUTBOUND is off: the server stays held until it starts without it.\n"
	}
	switch {
	case s.First:
		return "No server of this version has run on this database yet. The first one that starts without WERBOT_OUTBOUND=off records the database and the address by itself. On a restored backup or a copy start it with WERBOT_OUTBOUND=off.\n", nil
	case code == "" && len(s.Changed) > 0:
		return "Nothing to confirm: nobody has set up the installation yet. The next server that starts without WERBOT_OUTBOUND=off records the new values by itself:\n" + changesText(s) + off, nil
	case code == "":
		return "Nothing to confirm: this is the database of the installation, and its address is " + s.Now.Address + ".\n" + off, nil
	case done:
		return "Confirmed: " + s.Now.Address + ". A server that waits goes on within " + heldPoll.String() + ", and the next start does not stop.\n" + off, nil
	}
	a, err := marks.Awaiting(ctx)
	if err != nil {
		return "", err
	}
	text := changeText(s) + awaitingText(a, s.HostChanged()) + off +
		fmt.Sprintf("Do not confirm a copy beside the installation. To confirm:\n  %s --by %s --accept %s\n", command, by, code)
	if accept != "" {
		return text, fmt.Errorf("the code %q is for another change: nothing was confirmed", accept)
	}
	return text, errors.New("nothing was confirmed yet")
}

// confirmMarks is marks.Confirm on a database that may be older than its partitions reach:
// the event of a confirmation needs that of this month. They are made as at the start of a
// server, for the right person and code only, and stay if marks.Confirm refuses after all.
func confirmMarks(ctx context.Context, marks system.Installation, by, accept string) (s system.Standing, code string, done bool, err error) {
	s, code, _, err = marks.Confirm(ctx, by, "")
	if err != nil || code == "" || accept != code {
		return s, code, false, err
	}
	if err := audit.EnsurePartitions(ctx, marks.Pool); err != nil {
		return s, code, false, err
	}
	return marks.Confirm(ctx, by, accept)
}

const utcMinute = "2006-01-02 15:04 UTC"

func changeText(s system.Standing) string {
	if len(s.Changed) == 0 {
		return "The installation was never confirmed. It would be:\n" + changesText(s)
	}
	return "This is another database or address than the confirmed one:\n" + changesText(s)
}

// changesText has a line for each mark that has changed, or for all when none was confirmed.
func changesText(s system.Standing) string {
	var b strings.Builder
	before := s.Recorded.Marks()
	for i, m := range s.Now.Marks() {
		switch {
		case len(s.Changed) == 0 && m.Value != "": // no cluster number: it cannot be read
			fmt.Fprintf(&b, "  %s: %s\n", m.Name, m.Value)
		case slices.Contains(s.Changed, m.Name):
			fmt.Fprintf(&b, "  %s: %s, before %s\n", m.Name, m.Value, before[i].Value)
		}
	}
	return b.String()
}

// awaitingText says what a confirmation sets off; hostChanged: the gateways on other hosts
// know the server under a name that is no more.
func awaitingText(a system.Awaiting, hostChanged bool) string {
	var b strings.Builder
	line := func(n int64, format string) {
		if n > 0 {
			fmt.Fprintf(&b, "  "+format+"\n", n)
		}
	}
	line(a.Emails, "emails in the queue: %d")
	line(a.Jobs, "other jobs in the queue: %d")
	line(a.Passwords, "resources that can get a new password (rotation is on, and a session was open or an attempt waits): at most %d")
	for _, o := range a.Deletions {
		fmt.Fprintf(&b, "  organization %q is deleted for good from %s on\n", o.Name, o.Due.UTC().Format(utcMinute))
	}
	if hostChanged {
		line(a.Gateways, "gateways on other hosts that you have to connect again, as the host name has changed: %d")
	} else {
		line(a.Gateways-a.GatewaysEnded, "gateways on other hosts that connect again by themselves, with the certificate that this database knows: %d")
		if !a.GatewaysUntil.IsZero() {
			fmt.Fprintf(&b, "  the first of these certificates ends on %s. After that, the end and the last part of the recording of each session that was open at the stop are lost.\n",
				a.GatewaysUntil.UTC().Format(utcMinute))
		}
		line(a.GatewaysEnded, "gateways on other hosts that you have to connect again, as their certificate has ended: %d")
	}
	return "A confirmation sets off:\n  the deletions by age (recordings, audit events), where a retention is set\n" + b.String()
}
