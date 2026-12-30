package app

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/spf13/cobra"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/logging"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/webui"
	"github.com/werbot/werbot/sdk"
)

// Run executes the command in args and returns when it is done or ctx ends.
// A -help flag is not an error.
func Run(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	return RunWithOptions(ctx, args, getenv, stdout, Options{})
}

// NewRootCommand builds the werbot-server command with the server roles.
// server and gateway parse their own flags (DisableFlagParsing), so
// their single-dash flags and --help work as before.
func NewRootCommand(env cli.Env, opts Options) *cobra.Command {
	root := &cobra.Command{Use: "werbot-server", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(env.Stdout)
	root.SetErr(env.Stderr)
	root.AddCommand(
		&cobra.Command{
			Use: "server", Short: "Run the API server (--with-gateway adds the \"local\" gateway pool)", DisableFlagParsing: true,
			RunE: func(cmd *cobra.Command, args []string) error { return runServer(cmd.Context(), args, env, opts) },
		},
		&cobra.Command{
			Use: "gateway", Short: "Run an SSH gateway", DisableFlagParsing: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				gcfg, err := gateway.LoadConfig(args, env.Getenv)
				if err != nil {
					return err
				}
				level, format, err := config.LoadLogging(env.Getenv)
				if err != nil {
					return err
				}
				logger := logging.New(env.Stdout, level, format)
				setDefaultLog(cmd.Context(), logger)
				if err := initGatewayModules(cmd.Context(), &gcfg, sdk.Modules(), logger); err != nil {
					return err
				}
				return gateway.Run(cmd.Context(), gcfg, logger)
			},
		},
		&cobra.Command{
			Use: "web", Short: "Run the web UI server", Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				cfg, err := webui.LoadConfig(env.Getenv)
				if err != nil {
					return err
				}
				logger := logging.New(env.Stdout, cfg.LogLevel, cfg.LogFormat)
				setDefaultLog(cmd.Context(), logger)
				return webui.Run(cmd.Context(), cfg, uiFS(), logger)
			},
		},
		migrateCommand(env),
		setupCommand(env),
		purgeLeaveStorageCommand(env),
		recordingsCommand(env),
		installationCommand(env),
		inviteOwnerCommand(env, opts),
		detachOrganizationCommand(env),
		cli.VersionCommand(env),
		&cobra.Command{
			Use: "healthcheck", Short: "Probe /healthz of the local server", Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return healthcheck(cmd.Context(), cmp.Or(env.Getenv("WERBOT_HTTP_ADDR"), ":8080"))
			},
		},
	)
	return root
}

func runServer(ctx context.Context, args []string, env cli.Env, opts Options) error {
	var withGateway bool
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.BoolVar(&withGateway, "with-gateway", false, `also run an instance of the system gateway pool "local"`)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %q", fs.Args())
	}

	cfg, err := config.Load(env.Getenv)
	if err != nil {
		return err
	}
	logger := logging.WithOrg(logging.New(env.Stdout, cfg.LogLevel, cfg.LogFormat), contextOrg)
	setDefaultLog(ctx, logger)
	box, err := secretbox.New(cfg.SecretKey, cfg.PreviousSecretKeys)
	if err != nil {
		return err
	}
	mods := sdk.Modules()
	boot, err := bootstrap(ctx, cfg.DatabaseURL, box, mods)
	if err != nil {
		return err
	}
	octx, cancel := context.WithTimeout(ctx, 10*time.Second)
	pool, err := db.Open(octx, cfg.DatabaseURL)
	cancel()
	if err != nil {
		return err
	}
	defer pool.Close()
	inst := newInstallation(cfg, pool, logger)
	defer inst.remind(ctx)()
	return serve(ctx, cfg, logger, pool, mods, uiFS(), serveOpts{CA: boot.CA, Signer: boot.Signer, Box: box,
		WithGateway: withGateway, Getenv: env.Getenv, LicenseKeys: opts.LicenseKeys, OrgPlans: opts.OrgPlans, Hold: inst.hold, Standing: inst.standing.Load})
}

// setDefaultLog makes logger the default of slog, for the calls without a
// logger of their own, and of the log package at level Error: net/http reports
// a panic there, which no log level may hide. Only a role that runs as its
// binary does it: a server inside another process, as in a test, leaves the
// default of that process alone.
func setDefaultLog(ctx context.Context, logger *slog.Logger) {
	if cli.Name(ctx) == "" {
		return
	}
	slog.SetLogLoggerLevel(slog.LevelError)
	slog.SetDefault(logger)
}
