// Package pgnotify listens to several Postgres NOTIFY channels on one
// dedicated connection kept outside the pool.
package pgnotify

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// NOTIFY channels: OrgChanged carries an org id or "*" (all orgs), GeoIPChanged has no payload,
// ApprovalDecided carries "<gateway_instance_id>:<approval_id>" of a decided command approval,
// StreamOpen "<gateway_instance_id>:<ticket_id>" of a new stream ticket, SessionTerminate
// "<gateway_instance_id>:<session_id>" of a session to terminate, MFAConfirmed
// "<gateway_instance_id>:<challenge_id>" of a confirmed MFA challenge,
// LicenseChanged has no payload (the installation license was set, deleted or
// changed state), OAuthKeyChanged has none (the AS signing keys changed),
// OrgPlanChanged carries an org id or "*" (the plans of all orgs changed) and
// OrgStateChanged an org id (the state of the org changed or its key is gone).
const (
	OrgChanged       = "werbot_org_changed"
	GeoIPChanged     = "werbot_geoip_changed"
	ApprovalDecided  = "werbot_approval_decided"
	StreamOpen       = "werbot_stream_open"
	SessionTerminate = "werbot_session_terminate"
	MFAConfirmed     = "werbot_mfa_confirmed"
	LicenseChanged   = "werbot_license_changed"
	OAuthKeyChanged  = "werbot_oauth_key_changed"
	OrgPlanChanged   = "werbot_org_plan_changed"
	OrgStateChanged  = "werbot_org_state_changed"
)

// maxBackoff bounds how long after a failover the changes made meanwhile wait for the next try.
const (
	minBackoff = time.Second
	maxBackoff = 5 * time.Second
)

// closeTimeout bounds the connection close: a stalled socket must not hang session.
var closeTimeout = 5 * time.Second

func closeConn(ctx context.Context, conn *pgx.Conn) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	_ = conn.Close(cctx)
}

// Listen holds one dedicated connection outside the pool with LISTEN on every
// channel of handlers. onReconnect runs after each successful LISTEN of all
// channels (the first one included): notifications sent during a gap may be lost.
// onLost runs each time a connection attempt or the connection fails, before
// the connection is closed and before the retry; it does not run when ctx ends.
// handlers values, onReconnect and onLost must be non-nil.
// Handlers run sequentially in the Listen goroutine and must be fast.
// Returns nil after ctx.Done.
func Listen(ctx context.Context, pool *pgxpool.Pool, handlers map[string]func(payload string), onReconnect, onLost func()) error {
	channels := slices.Sorted(maps.Keys(handlers))
	backoff := minBackoff
	for ctx.Err() == nil {
		err := session(ctx, pool, channels, handlers, onReconnect, onLost, &backoff)
		if ctx.Err() != nil {
			return nil
		}
		slog.Warn("pgnotify: connection lost", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
	return nil
}

// session runs one connection until it fails; backoff is reset once LISTEN
// succeeded. onLost runs before the (possibly slow) close of a failed connection.
func session(ctx context.Context, pool *pgxpool.Pool, channels []string, handlers map[string]func(string), onReconnect, onLost func(), backoff *time.Duration) error {
	lost := func() {
		if ctx.Err() == nil {
			onLost()
		}
	}
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
	if err != nil {
		lost()
		return err
	}
	defer closeConn(ctx, conn)
	defer lost() // LIFO: runs before closeConn

	for _, ch := range channels {
		if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{ch}.Sanitize()); err != nil {
			return fmt.Errorf("listen %s: %w", ch, err)
		}
	}
	*backoff = minBackoff
	onReconnect()

	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		handlers[n.Channel](n.Payload)
	}
}
