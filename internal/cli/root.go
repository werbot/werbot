package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/werbot/werbot/internal/platform/version"
)

// Run executes the command in args and returns when it is done or ctx ends.
// A -help flag is not an error.
func Run(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	env := Env{Getenv: getenv, Stdin: os.Stdin, Stdout: stdout, Stderr: os.Stderr, OpenBrowser: OpenURL}
	if self, err := os.Executable(); err == nil && IsAskpass(args, getenv, self) {
		return RunAskpass(env, args[0]) // ssh runs werbot "<prompt>" for the MFA prompt of werbot ssh
	}
	root := NewRootCommand(env)
	if args == nil {
		args = []string{}
	}
	root.SetArgs(args)
	if err := root.ExecuteContext(ctx); !errors.Is(err, flag.ErrHelp) {
		return err
	}
	return nil
}

// NewRootCommand builds the werbot client command: the client commands and version.
func NewRootCommand(env Env) *cobra.Command {
	root := &cobra.Command{Use: "werbot", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(env.Stdout)
	root.SetErr(env.Stderr)
	root.AddCommand(Commands(env)...)
	root.AddCommand(&cobra.Command{
		Use: "version", Short: "Print the version", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			_, err := fmt.Fprintln(env.Stdout, version.String())
			return err
		},
	})
	return root
}
