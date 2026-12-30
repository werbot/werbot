package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// Grant starts the access of the request requestID, which waits for its decision:
// userID is a member of orgID with role for d from now. It returns when the access
// ends. It works in the caller's tx, which runs as werbot_system; the caller has
// checked who decides. ErrNotPending: no such request of this person in this
// organization, or its time is over.
//
// The database compares the membership with the request at the commit and refuses it
// there when they do not fit: the caller has to look at the error of the commit.
func (s *Service) Grant(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, role string, d time.Duration, reason string, requestID uuid.UUID) (time.Time, error) {
	if err := checkTerms(role, d); err != nil {
		return time.Time{}, err
	}
	if _, err := lock(ctx, tx, orgID, userID); err != nil {
		return time.Time{}, err
	}
	r, err := s.start(ctx, tx, orgID, userID, role, d, reason, requestID, nil)
	return r.ExpiresAt, err
}

// start is Grant under the locks of lock, by the owner decidedBy (nil: without one).
func (s *Service) start(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, role string, d time.Duration, reason string, requestID uuid.UUID, decidedBy *uuid.UUID) (Request, error) {
	q := dbq.New(tx)
	ends, err := q.AccessEnd(ctx, dbq.AccessEndParams{ID: requestID, OrgID: orgID, RequestedBy: &userID, DurationSecs: d.Seconds()})
	if err != nil {
		return Request{}, notPending(err)
	}
	if err := s.cfg.Identity.AddSupportMember(ctx, tx, orgID, userID, role, ends, requestID); err != nil {
		return Request{}, err
	}
	row, err := q.StartRequest(ctx, dbq.StartRequestParams{ID: requestID, OrgID: orgID, RequestedBy: &userID, Role: role,
		DurationSecs: d.Seconds(), ExpiresAt: ends, DecidedBy: decidedBy})
	if err != nil {
		return Request{}, notPending(err)
	}
	r := fromRow(row)
	return r, audit(ctx, tx, r, nil, "start", txStart, map[string]any{"user_id": userID, "role": r.Role, "expires_at": r.ExpiresAt.UTC(), "reason": reason})
}

func notPending(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotPending
	}
	return err
}

// lock locks the account of userID, orgID and the own memberships of userID until tx
// ends, and refuses an organization that is being deleted and a person who may support
// nobody (lockMemberships). Two transactions of one organization pass one after the
// other, so the second one sees the emergency access of the first.
func lock(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) (dbq.LockRequesterRow, error) {
	who, err := dbq.New(tx).LockRequester(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return who, fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return who, err
	}
	if err := orgstate.LockNotDeleted(ctx, tx, orgID); err != nil {
		return who, err
	}
	_, own, err := lockMemberships(ctx, tx, orgID, userID, &userID)
	if err == nil && !own {
		err = ErrNoOwnOrg
	}
	return who, err
}

// lockMemberships reports whether userID is an enabled owner of orgID, and own, whether
// requester (nil: not asked) may support others: an enabled member of an organization of
// their own that is not being deleted, and disabled in none. The memberships stay so until
// tx ends.
func lockMemberships(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, requester *uuid.UUID) (owner, own bool, err error) {
	rows, err := dbq.New(tx).LockMemberships(ctx, dbq.LockMembershipsParams{OrgID: orgID, Owner: userID, Requester: requester})
	blocked := false
	for _, m := range rows {
		owner = owner || m.Decides
		own = own || m.Opens
		blocked = blocked || m.Blocks
	}
	return owner, own && !blocked, err
}
