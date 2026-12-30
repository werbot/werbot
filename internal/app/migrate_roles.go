package app

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/sdk"
)

// migrateCommand is werbot-server migrate: bootstrap steps (0)-(2). Without
// the database roles it writes db.RolesSQL for the login of
// WERBOT_DATABASE_URL and the reason to stderr and exits 2;
// --print-roles-sql writes that SQL to stdout without connecting. --check
// migrates nothing (checkSchema).
func migrateCommand(env cli.Env) *cobra.Command {
	var printSQL, check bool
	cmd := &cobra.Command{
		Use: "migrate", Short: "Apply database migrations", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if printSQL {
				user, err := loginUser(env.Getenv("WERBOT_DATABASE_URL"))
				if err != nil {
					return err
				}
				_, err = fmt.Fprint(env.Stdout, db.RolesSQL(user))
				return err
			}
			cfg, err := config.Load(env.Getenv)
			if err != nil {
				return err
			}
			if check {
				return checkSchema(cmd.Context(), env, cfg.DatabaseURL, sdk.Modules())
			}
			_, err = bootstrap(cmd.Context(), cfg.DatabaseURL, nil, sdk.Modules())
			if errors.Is(err, db.ErrRolesMissing) {
				return rolesMissing(env, cfg.DatabaseURL, err)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&printSQL, "print-roles-sql", false,
		"print the SQL a database administrator runs once to create the database roles, then exit")
	cmd.Flags().BoolVar(&check, "check", false,
		"change nothing: exit 0 when no migration is pending, 3 when some are, with their list, and 1 on an error")
	cmd.MarkFlagsMutuallyExclusive("print-roles-sql", "check")
	return cmd
}

// loginUser is the user of the database URL, read without connecting.
func loginUser(url string) (string, error) {
	if url == "" {
		return "", errors.New("WERBOT_DATABASE_URL: required")
	}
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return "", fmt.Errorf("WERBOT_DATABASE_URL: %w", err)
	}
	return cfg.User, nil
}

// rolesMissing writes the roles SQL and err to stderr and returns err with
// exit code 2 (pkg/werbot.Main prints nothing more).
func rolesMissing(env cli.Env, url string, err error) error {
	user, uerr := loginUser(url)
	if uerr != nil {
		return uerr
	}
	if _, werr := fmt.Fprintf(env.Stderr, "%s\n%v\n", db.RolesSQL(user), err); werr != nil {
		return werr
	}
	return exitWith{2, err}
}

// exitWith ends the process with code and no message.
type exitWith struct {
	code int
	err  error
}

func (e exitWith) ExitCode() int { return e.code }

func (e exitWith) Error() string { return e.err.Error() }

func (e exitWith) Unwrap() error { return e.err }
