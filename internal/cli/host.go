package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"

	"github.com/spf13/cobra"

	"github.com/werbot/werbot/internal/hostagent"
)

// hostCommand is werbot host: it runs on an SSH host as root and needs no
// login, so Commands adds it after requireLogin.
func hostCommand(env Env) *cobra.Command {
	cmd := &cobra.Command{Use: "host", Short: "Enroll this SSH host and renew its host certificate", Args: cobra.NoArgs}
	cmd.AddCommand(hostEnrollCommand(env),
		hostSubcommand("renew", "Renew the host certificate (the daily timer runs it)", func(cmd *cobra.Command) error {
			return hostagent.Renew(cmd.Context(), hostEnv(env))
		}),
		hostSubcommand("status", "Show the enrolled host and its certificate", func(*cobra.Command) error {
			return hostagent.Status(hostEnv(env))
		}))
	return cmd
}

func hostSubcommand(sub, short string, run func(*cobra.Command) error) *cobra.Command {
	return &cobra.Command{
		Use: sub, Short: short, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkHostPlatform(runtime.GOOS, sub, os.Geteuid()); err != nil {
				return err
			}
			return run(cmd)
		},
	}
}

func hostEnrollCommand(env Env) *cobra.Command {
	var o hostagent.EnrollOptions
	var reg hostagent.Register
	var tokenFile string
	var register bool
	cmd := hostSubcommand("enroll", "Enroll this host with a join token and configure sshd", func(cmd *cobra.Command) error {
		if o.Server == "" {
			o.Server = env.Getenv("WERBOT_SERVER")
		}
		if o.Server == "" {
			return errors.New("--server is required")
		}
		if register {
			o.Register = &reg
		}
		token, err := openToken(env, tokenFile)
		if err != nil {
			return err
		}
		defer token.Close() //nolint:errcheck // read-only
		o.Token = token
		return hostagent.Enroll(cmd.Context(), hostEnv(env), o)
	})
	cmd.Use = "enroll --token-file <path|-> [flags]"
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error { return checkRegisterFlags(cmd, register) }
	f := cmd.Flags()
	f.StringVar(&o.Server, "server", "", "Werbot server URL (default WERBOT_SERVER)")
	f.StringVar(&tokenFile, "token-file", "", `file with the join token, "-" for stdin`)
	f.StringArrayVar(&o.Principals, "principal", nil, "host name or address of the certificate (repeatable; replaces the detected FQDN, hostname and addresses)")
	f.BoolVar(&register, "register", false, "register an ssh resource for this host")
	f.StringVar(&reg.Name, "name", "", "resource name (with --register)")
	f.StringVar(&reg.Login, "login", "", "resource login (with --register)")
	f.StringToStringVar(&reg.Labels, "label", nil, "resource label k=v (with --register; the join token's labels win)")
	f.StringVar(&reg.PoolID, "pool", "", "gateway pool id (with --register; default the only pool)")
	f.StringVar(&o.SSHDConfig, "sshd-config", hostagent.DefaultSSHDConfig, "sshd config to include the werbot settings in")
	f.BoolVar(&o.NoRestart, "no-restart", false, "do not reload sshd")
	_ = cmd.MarkFlagRequired("token-file")
	return cmd
}

// checkRegisterFlags requires --name and --login with --register and
// refuses the resource flags without it.
func checkRegisterFlags(cmd *cobra.Command, register bool) error {
	if register {
		for _, n := range []string{"name", "login"} {
			if !cmd.Flags().Changed(n) {
				return fmt.Errorf("--register needs --%s", n)
			}
		}
		return nil
	}
	for _, n := range []string{"name", "login", "label", "pool"} {
		if cmd.Flags().Changed(n) {
			return fmt.Errorf("--%s needs --register", n)
		}
	}
	return nil
}

// checkHostPlatform refuses werbot host outside linux and without root.
func checkHostPlatform(goos, sub string, euid int) error {
	if goos != "linux" {
		return fmt.Errorf("host %s is supported on linux only", sub)
	}
	if euid != 0 {
		return errors.New("werbot host must run as root")
	}
	return nil
}

// openToken opens the join token file, or stdin for "-": the token never
// travels in argv.
func openToken(env Env, path string) (io.ReadCloser, error) {
	if path == "-" {
		return io.NopCloser(env.Stdin), nil
	}
	f, err := os.Open(path) //nolint:gosec // the file root names with --token-file
	if err != nil {
		return nil, fmt.Errorf("join token: %w", err)
	}
	return f, nil
}

func hostEnv(env Env) hostagent.Env { return hostagent.Env{Out: env.Stdout} }
