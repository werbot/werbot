package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// orgPollInterval is how often an unenrolled embedded gateway looks for the
// first organization (created by Setup) and the first wait before it retries
// a failed enrollment; tests shorten it.
var orgPollInterval = 5 * time.Second

// maxEnrollRetry caps the doubling wait between failed enrollments. The token
// is reused until the server rejects it or it is half way to expiry.
const maxEnrollRetry = 5 * time.Minute

// tokenRefresh is the age at which an unused join token is replaced; tests
// shorten it.
var tokenRefresh = inventory.SystemJoinTokenTTL / 2

// runGateway runs the gateway instance; tests replace it.
var runGateway = gateway.Run

// embeddedGateway is what serve runs for --with-gateway; tests replace it.
var embeddedGateway = runEmbeddedGateway

// runEmbeddedGateway runs this replica's instance of the system pool "local"
// (werbot server --with-gateway) until ctx ends. It reaches the server over
// loopback: enrollment on the port of cfg.HTTPAddr, the tunnel on the port of
// cfg.GatewayAddr. It runs InitGateway of mods (the server's modules) first.
// Its first run serves SSH on sshLn (bound by serve; nil: it listens itself),
// later runs listen again: a run closes its listeners when it returns.
// An unenrolled instance waits for the first organization,
// then joins with a single-use system token. Database and enrollment errors
// before the instance is enrolled are logged and retried; a listen error or
// a failure after enrollment is returned. It returns nil when ctx ends.
func runEmbeddedGateway(ctx context.Context, cfg config.Config, getenv func(string) string, sshLn net.Listener,
	pool *pgxpool.Pool, mods []sdk.Module, gws *inventory.Gateways, reg *metrics.Registry, logger *slog.Logger) error {
	gcfg, err := embeddedConfig(ctx, cfg, getenv, mods, reg, logger)
	if err != nil {
		return err
	}
	gcfg.SSHListener = sshLn
	j := embeddedJoin{pool: pool, gws: gws, logger: logger}
	for wait := orgPollInterval; ; wait = min(2*wait, maxEnrollRetry) {
		var ok bool
		if ok, err = j.refresh(ctx, &gcfg); !ok {
			return nil // ctx ended while waiting
		}
		if err != nil {
			logger.Warn("embedded gateway: join token failed, retrying", "error", err, "retry_in", wait)
		} else {
			err = runGateway(ctx, gcfg, logger)
			gcfg.SSHListener = nil // closed by the run
			if runEnded(ctx, &gcfg, err, wait, logger) {
				return err
			}
		}
		if !sleep(ctx, wait) {
			return nil
		}
	}
}

// embeddedJoin keeps the join token of an unenrolled embedded gateway.
type embeddedJoin struct {
	pool   *pgxpool.Pool
	gws    *inventory.Gateways
	logger *slog.Logger
	minted time.Time // when the token was issued; zero without one
}

// refresh gives gcfg a join token unless the instance is enrolled or holds
// one younger than tokenRefresh. It reports false when ctx ended while
// waiting for the first organization; a failed mint clears the token and
// returns its error.
func (j *embeddedJoin) refresh(ctx context.Context, gcfg *gateway.Config) (bool, error) {
	if gateway.Enrolled(gcfg.DataDir) || gcfg.JoinToken != "" && time.Since(j.minted) <= tokenRefresh {
		return true, nil
	}
	org := firstOrganization(ctx, j.pool, j.logger)
	if org == uuid.Nil {
		return false, nil
	}
	token, err := j.gws.CreateSystemJoinToken(ctx, org)
	if err != nil {
		gcfg.JoinToken = ""
		return true, err
	}
	gcfg.JoinToken, j.minted = token, time.Now()
	return true, nil
}

// runEnded handles the end of a gateway run with err and reports whether
// runEmbeddedGateway returns it: ctx ended, the instance is enrolled or a
// listener failed. A spent or rejected token, or an expired certificate,
// drops the token so the next try mints one.
func runEnded(ctx context.Context, gcfg *gateway.Config, err error, wait time.Duration, logger *slog.Logger) bool {
	expired := errors.Is(err, gateway.ErrCertExpired)
	if expired || connect.CodeOf(err) == connect.CodePermissionDenied {
		gcfg.JoinToken = "" // spent or rejected, or a new identity is needed: mint a new one
	}
	if ctx.Err() != nil || gateway.Enrolled(gcfg.DataDir) || isListenError(err) {
		return true
	}
	if expired {
		logger.Warn("embedded gateway: certificate expired, enrolling again", "retry_in", wait)
	} else {
		logger.Warn("embedded gateway: enrollment failed, retrying", "error", err, "retry_in", wait)
	}
	return false
}

// embeddedConfig is the gateway config of runEmbeddedGateway, with mods
// initialized.
func embeddedConfig(ctx context.Context, cfg config.Config, getenv func(string) string, mods []sdk.Module,
	reg *metrics.Registry, logger *slog.Logger) (gateway.Config, error) {
	gcfg, err := gateway.LoadConfig(nil, getenv)
	if err != nil {
		return gcfg, err
	}
	if gcfg.ServerURL, err = loopbackURL("http", cfg.HTTPAddr); err != nil {
		return gcfg, err
	}
	if gcfg.TunnelURL, err = loopbackURL("https", cfg.GatewayAddr); err != nil {
		return gcfg, err
	}
	if getenv("WERBOT_GATEWAY_DATA_DIR") == "" {
		gcfg.DataDir = filepath.Join(cfg.DataDir, "gateway") // one identity per replica
	}
	gcfg.Metrics = reg
	// the server's own host and database stay out of reach unless the operator opts in
	gcfg.DenyLocalTargets, gcfg.DenyHosts = !cfg.LocalPoolAllowLoopback, databaseHosts(cfg.DatabaseURL)
	return gcfg, initGatewayModules(ctx, &gcfg, mods, logger)
}

// listenEmbeddedSSH binds the SSH address of the embedded gateway's
// WERBOT_GATEWAY_* config.
func listenEmbeddedSSH(getenv func(string) string) (net.Listener, error) {
	gcfg, err := gateway.LoadConfig(nil, getenv)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", gcfg.SSHAddr)
	if err != nil {
		return nil, fmt.Errorf("gateway ssh listen: %w", err)
	}
	return ln, nil
}

// isListenError reports whether err comes from binding a listener (port in
// use, bad address): retrying does not help.
func isListenError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "listen"
}

// sleep waits d and reports false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// loopbackURL is scheme://127.0.0.1:<port of addr>.
func loopbackURL(scheme, addr string) (string, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return "", fmt.Errorf("embedded gateway: want [host]:port, got %q", addr)
	}
	return scheme + "://" + net.JoinHostPort("127.0.0.1", port), nil
}

// firstOrganization checks every orgPollInterval until an organization exists
// and returns the oldest one; database errors are logged and retried. It
// returns uuid.Nil when ctx ends first.
func firstOrganization(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) uuid.UUID {
	for {
		var id uuid.UUID
		err := dbx.System(ctx, pool, dbx.ReasonBootstrap, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, "SELECT id FROM organization ORDER BY created_at LIMIT 1").Scan(&id)
		})
		switch {
		case ctx.Err() != nil:
			return uuid.Nil
		case err == nil:
			return id
		case !errors.Is(err, pgx.ErrNoRows):
			logger.Warn("embedded gateway: organization lookup failed, retrying", "error", err)
		}
		if !sleep(ctx, orgPollInterval) {
			return uuid.Nil
		}
	}
}

// databaseHosts are the network hosts of the server's database URL (unix socket
// paths left out); an unparsable URL gives none, as the server could not start.
func databaseHosts(databaseURL string) []string {
	pc, err := pgconn.ParseConfig(databaseURL)
	if err != nil {
		return nil
	}
	hosts := []string{pc.Host}
	for _, f := range pc.Fallbacks {
		hosts = append(hosts, f.Host)
	}
	var out []string
	for _, h := range hosts {
		if h != "" && !strings.HasPrefix(h, "/") && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}
