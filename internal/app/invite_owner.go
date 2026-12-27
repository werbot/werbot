package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"github.com/spf13/cobra"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/logging"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/sdk"
)

// inviteOwnerCommand is werbot-server invite-owner: the way back into an organization of
// which no owner can sign in. There is no RPC for it.
func inviteOwnerCommand(env cli.Env, opts Options) *cobra.Command {
	var org, email string
	cmd := &cobra.Command{
		Use: "invite-owner", Short: "Invite a new owner to an organization of which no owner can sign in", Args: cobra.NoArgs,
		Long: "Invite a new owner to an organization of which no owner can sign in.\n\n" +
			"It is refused while an active owner has a password, an identity provider to sign in with or an open session, and while the organization is suspended or being deleted. " +
			"The owners stay owners. Each of them gets an email, and the audit log of the organization keeps the invitation.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := uuid.Parse(org)
			if err != nil {
				return fmt.Errorf("--organization: %w", err)
			}
			in := &werbotv1.InviteMemberRequest{Email: email, Role: werbotv1.Role_ROLE_OWNER}
			if err := protovalidate.Validate(in); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			done, err := inviteOwner(ctx, env, opts, sdk.Modules(), id, in.GetEmail())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(env.Stdout, "%s is invited to own %q (%s). Emails go to this address and to the owners it has (%d).\n", email, done.OrgName, done.Reason, done.Owners)
			if err == nil && done.waits != "" {
				_, err = fmt.Fprintln(env.Stdout, done.waits)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&org, "organization", "", "id of the organization")
	cmd.Flags().StringVar(&email, "email", "", "email of the new owner: an address without an account, or of an account with a password")
	for _, name := range []string{"organization", "email"} {
		_ = cmd.MarkFlagRequired(name) // the flag exists
	}
	return cmd
}

// invitedOwner is the invitation and what its emails wait for in a held server; "":
// nothing.
type invitedOwner struct {
	identity.OperatorInvite
	waits string
}

// inviteOwner wires the services with mods, the license and the plans as the server
// does, for whether an owner can sign in depends on them, and starts none of them: the
// emails wait in the queue for the server.
func inviteOwner(ctx context.Context, env cli.Env, opts Options, mods []sdk.Module, orgID uuid.UUID, email string) (done invitedOwner, err error) {
	cfg, err := config.Load(env.Getenv)
	if err != nil {
		return done, err
	}
	box, err := secretbox.New(cfg.SecretKey, cfg.PreviousSecretKeys)
	if err != nil {
		return done, err
	}
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return done, err
	}
	defer pool.Close()
	ca, err := tlsca.LoadOrCreate(ctx, tlsca.PostgresStore(pool), box) // the server has created it; another secret key fails here
	if err != nil {
		return done, err
	}
	logger, reg := logging.New(env.Stderr, "warn", cfg.LogFormat), metrics.NewRegistry()
	s, err := newServices(ctx, cfg, pool, box, ca, nil, reg, logger) // no signer: nothing here writes a recording
	if err != nil {
		return done, err
	}
	defer s.Keys.Close()
	if err := errors.Join(loadLicenses(ctx, cfg, pool, s, opts.LicenseKeys, logger), s.Plans.SetSource(opts.OrgPlans)); err != nil {
		return done, err
	}
	host, err := initModules(ctx, http.NewServeMux(), pool, s, mods, &subscriptions{}, reg, cfg.AuditRetention, cfg.SafeHTTPAllow, logger)
	if err != nil {
		return done, err
	}
	defer host.Close()
	standing, _, err := marksOf(cfg, pool).Look(ctx) // it changes nothing, so before the invitation
	if err != nil {
		return done, err
	}
	done.waits = heldMail(standing)
	done.OperatorInvite, err = s.Identity.InviteOwnerByOperator(ctx, orgID, email)
	return done, err
}

// heldMail says what the emails of a server that stands as s wait for; "": nothing.
func heldMail(s system.Standing) string {
	if s.Held == "" {
		return ""
	}
	text := "The emails wait: " + heldMessage(s) + "."
	if s.Unconfirmed {
		text += "\nTo confirm it: " + confirmCommand
	}
	return text
}
