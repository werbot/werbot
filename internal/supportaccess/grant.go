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
	r, err := s.start(ctx, tx, orgID, userID, role, d, reason, requestID)
	return r.ExpiresAt, err
}

// start is Grant under the locks of lock.
func (s *Service) start(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, role string, d time.Duration, reason string, requestID uuid.UUID) (Request, error) {
	q := dbq.New(tx)
	ends, err := q.AccessEnd(ctx, dbq.AccessEndParams{ID: requestID, OrgID: orgID, RequestedBy: &userID, DurationSecs: d.Seconds()})
	if err != nil {
		return Request{}, notPending(err)
	}
	if err := s.cfg.Identity.AddSupportMember(ctx, tx, orgID, userID, role, ends, requestID); err != nil {
		return Request{}, err
	}
	row, err := q.StartRequest(ctx, dbq.StartRequestParams{ID: requestID, OrgID: orgID, RequestedBy: &userID, Role: role,
		DurationSecs: d.Seconds(), ExpiresAt: ends})
	if err != nil {
		return Request{}, notPending(err)
	}
	r := fromRow(row)
	return r, audit(ctx, tx, r, nil, "start", map[string]any{"user_id": userID, "role": r.Role, "expires_at": r.ExpiresAt.UTC(), "reason": reason})
}

func notPending(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotPending
	}
	return err
}

// lock locks the account of userID and then orgID until tx ends, and refuses an
// organization that is being deleted. Two transactions of one organization pass one
// after the other, so the second one sees the emergency access of the first.
func lock(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) (dbq.LockRequesterRow, error) {
	who, err := dbq.New(tx).LockRequester(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return who, fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return who, err
	}
	return who, orgstate.LockNotDeleted(ctx, tx, orgID)
}

// closeExpired closes the request of userID in orgID whose time is over, when nobody
// has done it yet: it would keep the person from asking again. An access ends with
// it. tx has the locks of lock.
func (s *Service) closeExpired(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) error {
	q := dbq.New(tx)
	id, err := q.ExpiredRequest(ctx, dbq.ExpiredRequestParams{OrgID: orgID, RequestedBy: &userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.cfg.Identity.RemoveSupportMember(ctx, tx, orgID, userID, id); err != nil {
		return err
	}
	row, err := q.CloseExpiredRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) { // somebody else closed it meanwhile
		return nil
	}
	if err != nil {
		return err
	}
	r := fromRow(row)
	if r.StartedAt == nil {
		return audit(ctx, tx, r, nil, "expire", nil)
	}
	return audit(ctx, tx, r, nil, "end", map[string]any{"reason": "expired"})
}
