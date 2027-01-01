package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/werbot/werbot/internal/platform/version"
)

// Run executes the command in args and returns when it is done or ctx ends.
// A -help flag is not an error.
func Run(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	env := Env{Getenv: getenv, Stdin: os.Stdin, Stdout: stdout, Stderr: os.Stderr, OpenBrowser: OpenURL, Interactive: term.IsTerminal(int(os.Stdin.Fd()))}
	if self, err := os.Executable(); err == nil && IsAskpass(args, getenv, self) {
		return runAskpass(env, args[0]) // ssh runs werbot "<prompt>" for the MFA prompt of werbot ssh
	}
	return Execute(ctx, NewRootCommand(env), args)
}

type nameKey struct{}

// WithName returns ctx carrying the binary name for Execute: werbot.Main
// sets it, so a build like werbot-server-ee shows its own name in --help.
func WithName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, nameKey{}, name)
}

// Name is the binary name ctx carries (WithName); "" in a command that another
// process runs, such as a test.
func Name(ctx context.Context) string {
	name, _ := ctx.Value(nameKey{}).(string)
	return name
}

// Execute runs root with args (nil: none), named after the binary when ctx
// carries its name (WithName). A -help flag is not an error.
func Execute(ctx context.Context, root *cobra.Command, args []string) error {
	if args == nil {
		args = []string{}
	}
	if name := Name(ctx); name != "" {
		root.Use = name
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
	root.AddCommand(commands(env)...)
	root.AddCommand(VersionCommand(env))
	return root
}

// VersionCommand prints the version; both binaries use it.
func VersionCommand(env Env) *cobra.Command {
	return &cobra.Command{
		Use: "version", Short: "Print the version", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			_, err := fmt.Fprintln(env.Stdout, version.String())
			return err
		},
	}
}
