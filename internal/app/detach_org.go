package app

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// detachOrganizationCommand is werbot-server detach-organization: the way out of an MSP for
// its customer. There is no RPC for it.
func detachOrganizationCommand(env cli.Env) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use: "detach-organization <id>", Short: "Detach an organization from the MSP that created it", Args: cobra.ExactArgs(1),
		Long: "Detach an organization from the MSP that created it. Do it only after an owner of the organization has asked for it.\n\n" +
			"Without --yes the command names the organization and its MSP and changes nothing.\n\n" +
			"The access of the MSP ends, its requests expire, its quotas go, and MSP access is on approval again. The organization keeps everything else, " +
			"also people of the MSP who are ordinary members: its owners remove them.\n\n" +
			"The organization leaves the usage report of the MSP at once, also for past days. Ask the MSP to download the report first.\n\n" +
			"It is refused for an organization without an enabled owner (see invite-owner) and for one that is blocked or being deleted. " +
			"No command makes the organization a child again. The audit logs of the organization, of the MSP and of the installation keep the event.",
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := uuid.Parse(args[0])
			if err != nil {
				return fmt.Errorf("organization id: %w", err)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			var done orglife.Detached
			if err := withServices(ctx, env, func(_ config.Config, s *services, _ *metrics.Registry) (err error) {
				if yes {
					done, err = s.lifecycle().Detach(ctx, id)
					return err
				}
				if done, err = s.lifecycle().Detachable(ctx, id); err != nil {
					return err
				}
				return fmt.Errorf("nothing has changed: %q (%s) is a child of %q (%s); run the command again with --yes to detach it", done.Name, id, done.ParentName, done.ParentID)
			}); err != nil {
				return err
			}
			_, err = fmt.Fprintf(env.Stdout, "%q (%s) is no longer a child of %q (%s).\nQuotas removed: %s.\n", done.Name, id, done.ParentName, done.ParentID, quotaList(done.Quotas))
			return err
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "detach the organization; without it the command only names it and its MSP")
	return cmd
}

// quotaList is quotas as text, "none" without one.
func quotaList(quotas map[string]int64) string {
	if len(quotas) == 0 {
		return "none"
	}
	var out []string
	for _, limit := range slices.Sorted(maps.Keys(quotas)) {
		out = append(out, fmt.Sprintf("%s %d", limit, quotas[limit]))
	}
	return strings.Join(out, ", ")
}
