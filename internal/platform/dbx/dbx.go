// Package dbx runs database work in transactions that carry the caller's
// organization context as werbot_app (InOrg) or an explicit system reason as
// werbot_system (System).
package dbx

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Reason names why a system (no-organization) transaction is needed.
// Callers are only the packages on the system_callers list.
type Reason string

// System transaction reasons.
const (
	ReasonLogin       Reason = "login"
	ReasonSetup       Reason = "setup"
	ReasonBootstrap   Reason = "bootstrap"
	ReasonTunnel      Reason = "tunnel"
	ReasonPartitions  Reason = "partitions"
	ReasonRetention   Reason = "retention"
	ReasonFanout      Reason = "fanout"
	ReasonInstance    Reason = "instance"
	ReasonDomains     Reason = "domains"
	ReasonSupport     Reason = "support"
	ReasonPurge       Reason = "purge"
	ReasonUsage       Reason = "usage"
	ReasonModule      Reason = "module"
	ReasonSession     Reason = "session"
	ReasonEnroll      Reason = "enroll"
	ReasonMaintenance Reason = "maintenance"
	ReasonRate        Reason = "rate"
	ReasonCluster     Reason = "cluster"
)

// ErrNoOrg means InOrg was called without an organization.
var ErrNoOrg = errors.New("dbx: organization context required")

// InOrg runs fn in a transaction as werbot_app with werbot.org_id and
// werbot.user_id set for the transaction; user may be uuid.Nil (empty
// werbot.user_id). org == uuid.Nil is ErrNoOrg before the pool is touched.
func InOrg(ctx context.Context, pool *pgxpool.Pool, org, user uuid.UUID, fn func(pgx.Tx) error) error {
	if org == uuid.Nil {
		return ErrNoOrg
	}
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{BeginQuery: beginInOrg("BEGIN", org, user) + setLockWait(ctx) + setStatementTimeout(ctx)}, fn)
}

// InOrgReadOnly is InOrg in a read-only repeatable-read transaction: every
// read of fn sees one snapshot.
func InOrgReadOnly(ctx context.Context, pool *pgxpool.Pool, org, user uuid.UUID, fn func(pgx.Tx) error) error {
	if org == uuid.Nil {
		return ErrNoOrg
	}
	begin := beginInOrg("BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY", org, user)
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{BeginQuery: begin}, fn)
}

// beginInOrg switches the role and sets the context in the BEGIN round trip.
// pgx sends a statement without arguments over the simple protocol, which
// allows several statements in one message. The values are inlined as
// literals, which is safe only because they come from typed uuid.UUID
// values: String() yields hex digits and dashes. Never pass a
// caller-supplied string here.
func beginInOrg(begin string, org, user uuid.UUID) string {
	return begin + "; SET LOCAL ROLE werbot_app; SELECT set_config('werbot.org_id', '" + org.String() +
		"', true), set_config('werbot.user_id', '" + userID(user) + "', true)"
}

// userID is the werbot.user_id of user: empty for uuid.Nil.
func userID(user uuid.UUID) string {
	if user == uuid.Nil {
		return ""
	}
	return user.String()
}

// beginSystem switches the role in the BEGIN round trip.
const beginSystem = "BEGIN; SET LOCAL ROLE werbot_system"

// System runs fn in a transaction as werbot_system, without organization
// context. reason == "" is an error before the pool is touched.
func System(ctx context.Context, pool *pgxpool.Pool, reason Reason, fn func(pgx.Tx) error) error {
	if err := systemTx(reason); err != nil {
		return err
	}
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{BeginQuery: beginSystem + setLockWait(ctx)}, fn)
}

// AsSystem runs fn as werbot_system within tx of InOrg: for a question about more than the
// organization of tx that must be asked under its locks. Then tx runs as werbot_app in its
// organization again, also after an error of fn that keeps tx usable.
func AsSystem(ctx context.Context, tx pgx.Tx, reason Reason, fn func() error) error {
	if err := systemTx(reason); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE werbot_system"); err != nil {
		return err
	}
	err := fn()
	if _, back := tx.Exec(ctx, "SET LOCAL ROLE werbot_app"); err == nil {
		err = back
	}
	return err
}

// systemTx checks reason, then logs and counts the system transaction.
func systemTx(reason Reason) error {
	if reason == "" {
		return errors.New("dbx: system reason required")
	}
	slog.Debug("db system tx", "reason", reason)
	countSystemTx(reason)
	return nil
}
