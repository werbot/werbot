package auditlog

import (
	"cmp"
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// WriteSessions is Write for an event of the system or a gateway about each of sessions,
// of the organization of e. It is one statement: there can be thousands of them, and with a
// statement for each the round trips take most of the time.
func WriteSessions(ctx context.Context, tx pgx.Tx, e Event, sessions []uuid.UUID) error {
	return writeTargets(ctx, tx, e, "session", markSQL("$1", "target.id", ""), sessions)
}

// WriteUsers is WriteSessions for an event about each of users, whose data names no session.
func WriteUsers(ctx context.Context, tx pgx.Tx, e Event, users []uuid.UUID) error {
	return writeTargets(ctx, tx, e, "user", "", users)
}

// writeTargets writes e about each of ids, of the type target; mark is the SQL of the
// request of support access when neither e nor the principal names one.
func writeTargets(ctx context.Context, tx pgx.Tx, e Event, target, mark string, ids []uuid.UUID) error {
	if e.OrgID == nil || (e.ActorKind != "system" && e.ActorKind != "gateway") || e.ActorUserID != nil || !e.At.IsZero() {
		return fmt.Errorf("auditlog: %s: not an event of the system or a gateway in an organization", e.Action)
	}
	e.TargetType = target
	e.SupportRequestID = cmp.Or(e.SupportRequestID, principalOf(ctx, e).SupportRequestID)
	args, err := values(e)
	if err != nil {
		return err
	}
	const targetID = 5 // in columns
	args[targetID] = ids
	if e.SupportRequestID != nil {
		mark = ""
	}
	if _, err := tx.Exec(ctx, columns+" SELECT $1, $2, $3, $4, $5, target.id::text, $7, $8::jsonb"+mark+
		" FROM unnest($6::uuid[]) AS target(id)", args...); err != nil {
		return fmt.Errorf("auditlog: insert: %w", err)
	}
	return nil
}
