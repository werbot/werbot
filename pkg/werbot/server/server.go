//go:build !windows

// Package server is the werbot-server entry point for builds that add
// modules: their main is werbot.Main(name, server.Run) with blank imports of
// the modules. It runs on Linux and macOS only, like werbot-server.
package server

import (
	"context"
	"io"

	"github.com/werbot/werbot/internal/app"
)

// Run runs the werbot-server command line in args (the roles server,
// gateway, web, migrate, setup, invite-owner, detach-organization, version and
// healthcheck) with the modules registered in sdk, until it is done or ctx ends.
func Run(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	return app.Run(ctx, args, getenv, stdout)
}
