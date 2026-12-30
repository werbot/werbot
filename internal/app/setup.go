package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db"
)

// errSetupArgs stands for every error in the arguments: one of them may be a password.
var errSetupArgs = errors.New("setup takes only the flags --email, --login, --name and --organization, each with a value; " +
	"the password is read from the terminal or standard input")

// setupCommand is werbot-server setup: the first setup of the web UI, run by the
// operator on the server. Unlike the setup page it works whenever nobody has an
// account. The password never is an argument or in the environment.
func setupCommand(env cli.Env) *cobra.Command {
	in := &werbotv1.SetupRequest{}
	cmd := &cobra.Command{
		Use: "setup", Short: "Create the first account and its organization on an installation without accounts",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return errSetupArgs
			}
			return nil
		},
		Long: "Create the first account, which is the instance admin, and its organization. It works only while nobody has an account.\n" +
			"The password is asked on the terminal or read as one line from standard input.",
		RunE: func(cmd *cobra.Command, _ []string) (err error) {
			if in.Password, err = readNewPassword(cmd.Context(), env); err != nil {
				return err
			}
			return runSetup(cmd.Context(), env, in)
		},
	}
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error { return errSetupArgs })
	cmd.Flags().StringVar(&in.Email, "email", "", "email of the account")
	cmd.Flags().StringVar(&in.Login, "login", "", "login of the account")
	cmd.Flags().StringVar(&in.Name, "name", "", "name of the person")
	cmd.Flags().StringVar(&in.OrganizationName, "organization", "", "name of the new organization")
	for _, name := range []string{"email", "login", "name", "organization"} {
		_ = cmd.MarkFlagRequired(name) // the flag exists
	}
	return cmd
}

// runSetup runs the setup of in, which obeys the rules of the RPC (protovalidate).
func runSetup(ctx context.Context, env cli.Env, in *werbotv1.SetupRequest) error {
	if err := protovalidate.Validate(in); err != nil {
		return err
	}
	cfg, err := config.Load(env.Getenv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := identity.New(pool, nil, identity.Config{WebURL: cfg.WebURL}).SetupByOperator(ctx, identity.SetupInputOf(in)); err != nil {
		return err
	}
	_, err = fmt.Fprintf(env.Stdout, "%s is the instance admin and the owner of %q. Sign in at %s/login.\n", in.GetEmail(), in.GetOrganizationName(), cfg.WebURL)
	return err
}

// readNewPassword asks for a new password twice on a terminal, without echo, until ctx
// ends; otherwise it is the first line of standard input.
func readNewPassword(ctx context.Context, env cli.Env) (string, error) {
	f, ok := env.Stdin.(interface{ Fd() uintptr })
	if !ok || !term.IsTerminal(int(f.Fd())) {
		b, err := io.ReadAll(io.LimitReader(env.Stdin, 4<<10)) // more than any password
		line, _, _ := strings.Cut(string(b), "\n")
		return strings.TrimSuffix(line, "\r"), err
	}
	password, err := askPassword(ctx, env.Stderr, int(f.Fd()), "Password: ")
	if err != nil {
		return "", err
	}
	again, err := askPassword(ctx, env.Stderr, int(f.Fd()), "Password again: ")
	if err == nil && again != password {
		err = errors.New("the passwords differ")
	}
	return password, err
}

// askPassword reads one line of the terminal fd without echo. When ctx ends (Ctrl+C) it
// turns the echo on again; the read goes on until the process ends.
func askPassword(ctx context.Context, out io.Writer, fd int, prompt string) (string, error) {
	state, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprint(out, prompt)
	defer fmt.Fprintln(out) //nolint:errcheck // a line break after the prompt
	var line []byte
	read := make(chan error, 1)
	go func() {
		var err error
		line, err = term.ReadPassword(fd)
		read <- err
	}()
	select {
	case err := <-read:
		return string(line), err
	case <-ctx.Done():
		return "", errors.Join(ctx.Err(), term.Restore(fd, state))
	}
}
