package auditlog

import (
	"cmp"
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// WriteSessions is Write for an event of the system about each of sessions, of the
// organization of e. It is one statement: there can be thousands of them, and with a
// statement for each the round trips take most of the time.
func WriteSessions(ctx context.Context, tx pgx.Tx, e Event, sessions []uuid.UUID) error {
	if e.OrgID == nil || e.ActorKind != "system" || e.ActorUserID != nil || !e.At.IsZero() {
		return fmt.Errorf("auditlog: %s: not an event of the system in an organization", e.Action)
	}
	e.TargetType = "session"
	e.SupportRequestID = cmp.Or(e.SupportRequestID, principalOf(ctx, e).SupportRequestID)
	args, err := values(e)
	if err != nil {
		return err
	}
	const targetID = 5 // in columns
	args[targetID] = sessions
	mark := ""
	if e.SupportRequestID == nil {
		mark = markSQL("$1", "target.id", "")
	}
	if _, err := tx.Exec(ctx, columns+" SELECT $1, $2, $3, $4, $5, target.id::text, $7, $8::jsonb"+mark+
		" FROM unnest($6::uuid[]) AS target(id)", args...); err != nil {
		return fmt.Errorf("auditlog: insert: %w", err)
	}
	return nil
}
