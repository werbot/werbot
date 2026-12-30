package app

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/werbot/werbot/internal/identity/oauth"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/migrations"
	"github.com/werbot/werbot/sdk"
)

// bootstrapped is what werbot server takes from bootstrap.
type bootstrapped struct {
	CA     *tlsca.CA
	Signer *session.Signer
}

// bootstrap is the only place for one-off startup work (contract §1.6). It runs
// the steps under db.BootstrapLock, so replicas starting together take turns:
// waiting for the lock is bounded only by ctx, and a second replica sees the
// finished schema instead of failing. Later stages append steps to the closure
// in this order: (0) db.EnsureRoles, then bpool.Reset so the next
// connections run as werbot_owner, (1) goose Up, (1a) the migrations of mods
// (the server's modules), (2) migrateRest (jobs.Migrate, then
// audit.EnsurePartitions), (3) tlsca.LoadOrCreate,
// (4) session.LoadSigner, (5) oauth.EnsureSigningKey. box == nil is werbot
// migrate: steps (0)-(2) only.
func bootstrap(ctx context.Context, databaseURL string, box *secretbox.Box, mods []sdk.Module) (bootstrapped, error) {
	octx, cancel := context.WithTimeout(ctx, 10*time.Second)
	bpool, err := db.OpenBootstrap(octx, databaseURL)
	cancel()
	if err != nil {
		return bootstrapped{}, fmt.Errorf("bootstrap: %w", err)
	}
	defer bpool.Close()
	var out bootstrapped
	err = db.WithLock(ctx, bpool, db.BootstrapLock, func(ctx context.Context) error {
		// (0) roles, (1) goose Up, (1a) module migrations.
		if err := migrate(ctx, bpool, mods); err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
		// (2) River schema and audit partitions. Shares bpool (MaxConns 2:
		// lock + this connection).
		if err := migrateRest(ctx, bpool); err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
		if box == nil {
			return nil
		}
		// (3) gateway tunnel CA: the first replica creates it, the others load it.
		var err error
		if out.CA, err = tlsca.LoadOrCreate(ctx, tlsca.PostgresStore(bpool), box); err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
		// (4) recording manifest signing key: created once, loaded by every replica.
		if out.Signer, err = session.LoadSigner(ctx, bpool, box); err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
		// (5) OAuth token signing key and CryptoKey: created once; serve loads them.
		if err = oauth.EnsureSigningKey(ctx, bpool, box); err != nil {
			return fmt.Errorf("bootstrap: %w", err)
		}
		return nil
	})
	if err != nil {
		return bootstrapped{}, err
	}
	return out, nil
}

// migrate is bootstrap steps (0), (1) and (1a): db.EnsureRoles (without the
// roles nothing else runs: db.ErrRolesMissing), then bpool.Reset so the next
// connections run as werbot_owner, goose Up of the core and the migrations
// of mods. sqlDB is closed before it returns, otherwise bpool.Close waits for
// its connection.
func migrate(ctx context.Context, bpool *pgxpool.Pool, mods []sdk.Module) error {
	if err := db.EnsureRoles(ctx, bpool); err != nil {
		return err
	}
	bpool.Reset()
	sqlDB := stdlib.OpenDBFromPool(bpool)
	err := db.Migrate(ctx, sqlDB, migrations.FS)
	if err == nil {
		err = hostmodules.Migrate(ctx, sqlDB, mods)
	}
	if cerr := sqlDB.Close(); err == nil {
		err = cerr
	}
	return err
}
