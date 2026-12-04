// Package werbot is the entry point of the werbot and werbot-server binaries.
package werbot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// RunFunc runs a binary's command line until it is done or ctx ends.
type RunFunc func(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error

// Main runs run until one of stopSignals. An error with an ExitCode method
// ends the process with that code and no message; any other error prints
// "<name>: <err>" and exits 1.
func Main(name string, run RunFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdout)
	stop()
	code, report := exitCode(err)
	if report {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
	}
	if code != 0 {
		os.Exit(code)
	}
}

// exitCode maps err to a process exit code; report says to print err.
func exitCode(err error) (code int, report bool) {
	if err == nil {
		return 0, false
	}
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) {
		return ec.ExitCode(), false
	}
	return 1, true
}

// stopSignals end the CLI: SIGINT, SIGTERM and SIGHUP (terminal closed)
// unless the process started with SIGHUP ignored (nohup).
func stopSignals() []os.Signal {
	sigs := []os.Signal{syscall.SIGINT, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	return sigs
}
