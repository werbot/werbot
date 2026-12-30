package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db"
)

// purgeLeaveStorageCommand is werbot-server purge-leave-storage: an operator ends the
// wait of a purge for a storage that the installation does not use any more
// (organization.purge_blocked with the reason former_storage).
func purgeLeaveStorageCommand(env cli.Env) *cobra.Command {
	var org, store, by string
	cmd := &cobra.Command{
		Use: "purge-leave-storage", Short: "Let the purge of an organization end without a storage the installation no longer uses", Args: cobra.NoArgs,
		Long: "Let the purge of an organization end without a storage the installation no longer uses.\n\nNothing in the storage is deleted. " +
			"A storage that got another name, by its endpoint or its directory, counts as another one: give up the old name when the purge has emptied the storage under the new one.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := uuid.Parse(org)
			if err != nil {
				return fmt.Errorf("--organization: %w", err)
			}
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
			where, err := orglife.LeaveStorage(ctx, pool, id, store, by)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(env.Stdout, "Left in storage %q: %s. Nothing there was deleted. The purge goes on without it at its next run.\n", store, where)
			return err
		},
	}
	cmd.Flags().StringVar(&org, "organization", "", "id of the organization whose purge waits")
	cmd.Flags().StringVar(&store, "storage", "", "the storage to give up, as organization.purge_blocked names it: fs or s3, with a place if it has one")
	cmd.Flags().StringVar(&by, "by", "", "email of the instance admin who answers for it")
	for _, name := range []string{"organization", "storage", "by"} {
		_ = cmd.MarkFlagRequired(name) // the flag exists
	}
	return cmd
}
