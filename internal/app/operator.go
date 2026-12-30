package app

import (
	"context"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/logging"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/platform/tlsca"
)

// withServices runs do with the services of the server that env configures, for a command of
// whoever runs it. None of them is started: what they put in the queue waits for the server.
func withServices(ctx context.Context, env cli.Env, do func(cfg config.Config, s *services, reg *metrics.Registry) error) error {
	cfg, err := config.Load(env.Getenv)
	if err != nil {
		return err
	}
	box, err := secretbox.New(cfg.SecretKey, cfg.PreviousSecretKeys)
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	ca, err := tlsca.LoadOrCreate(ctx, tlsca.PostgresStore(pool), box) // the server has created it; another secret key fails here
	if err != nil {
		return err
	}
	reg := metrics.NewRegistry()
	s, err := newServices(ctx, cfg, pool, box, ca, nil, reg, logging.New(env.Stderr, "warn", cfg.LogFormat)) // no signer: nothing here writes a recording
	if err != nil {
		return err
	}
	defer s.Keys.Close()
	return do(cfg, s, reg)
}
