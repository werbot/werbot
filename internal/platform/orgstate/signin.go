package orgstate

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// How long one try of a sign-in may take.
const (
	// signInWait is from its first statement to its last one. It is shorter than the removal
	// of the right of an instance admin waits for one lock (identity.adminWait).
	signInWait = 2 * time.Second
	// signInOrgWait is for the locks of the organization, which it waits for with the account:
	// a sign-in to another organization waits for that account.
	signInOrgWait = 500 * time.Millisecond
)

// ErrSignInBusy ends a sign-in that others have held up in every try. Nothing has changed and
// no code, token or approval is spent.
var ErrSignInBusy = fmt.Errorf("busy, try again later: %w", apperr.ErrUnavailable)

// AccountLock is how a sign-in locks the account.
type AccountLock string

const (
	// ShareAccount lets other sign-ins of the person go on beside it.
	ShareAccount AccountLock = "SHARE"
	// ChangeAccount is for one that changes the account later, or a row that a change of it reaches.
	ChangeAccount AccountLock = "NO KEY UPDATE"
)

// lockInQueue stands in the queue of the person $2 with others and then locks the account:
// the row is locked only after the rest of the statement has its rows.
const lockInQueue = `WITH q AS MATERIALIZED (SELECT pg_advisory_xact_lock_shared($1, hashtext($2::uuid::text)))
SELECT FROM q, users u WHERE u.id = $2::uuid FOR `

// SignIn runs fn, which opens a session of user or approves one, in a transaction of begin. It
// stands in the queue of user as a decision about support access does (QueueDecision): whoever
// takes the right of an instance admin from user waits for the sign-ins before it only. Then
// it locks the account. While others hold it up it tries again (dbx.Again) and in the end
// returns ErrSignInBusy. uuid.Nil is for a person without an account: it locks none, so
// nobody waits for it, and it may wait for the organization in the whole try.
func SignIn(ctx context.Context, begin func(context.Context, func(pgx.Tx) error) error, user uuid.UUID, lock AccountLock, fn func(context.Context, pgx.Tx) error) error {
	orgWait := signInOrgWait
	if user == uuid.Nil {
		orgWait = signInWait
	}
	return dbx.Again(ctx, ErrSignInBusy, begin, func(ctx context.Context, tx pgx.Tx) error {
		tx, err := dbx.Holding(ctx, tx, signInWait, orgWait, lockInQueue+string(lock)+" OF u", requesterQueue, user)
		if err != nil {
			return fmt.Errorf("orgstate: account of a sign-in: %w", err)
		}
		return fn(ctx, tx)
	})
}
