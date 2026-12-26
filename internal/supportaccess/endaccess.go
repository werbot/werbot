package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// cleanUpWait bounds what is done after the access is over, for as long as somebody waits
// for the answer.
const cleanUpWait = 3 * time.Second

// errPending: the request of endAccess has no access yet.
var errPending = fmt.Errorf("request is pending: %w", ErrNotActive)

// Revoke ends the active access id at once, in every state of the organization (endAccess).
// The owner is read after the wait for the turn and not locked: a revoke beside the loss
// of the role counts as one before it, and whoever has the row of the owner, as the
// deletion of another account, does not hold it up.
func (s *Service) Revoke(ctx context.Context, p principal.Principal, id uuid.UUID) (Request, error) {
	if !decides(p) {
		return Request{}, errNotOwner
	}
	return s.endAccess(ctx, id, p.UserID, func(r Request) bool { return r.OrgID == p.OrgID }, func(q *dbq.Queries) error {
		owner, err := q.IsOwner(ctx, dbq.IsOwnerParams{OrgID: p.OrgID, UserID: p.UserID})
		if err == nil && !owner {
			err = errNotOwner
		}
		return err
	}, closing{status: statusRevoked, verb: "revoke", by: &p.UserID})
}

// endAccess ends the active access id, which is mine, as c says, for caller, whom may
// (nil: nobody) asks once more after the wait. It has two steps. The first one disables
// the membership, which gives no access from then on, and writes the event. It waits for
// nobody outside the organization: it locks neither the account of the person, which
// other organizations of theirs and the person can keep busy, nor the organization. The
// second one is the clean-up: the live sessions are asked to end and the request is
// closed with the sign-ins and the membership. When it does not get that far, the access
// is over all the same, and Expire does the rest.
func (s *Service) endAccess(ctx context.Context, id, caller uuid.UUID, mine func(Request) bool, may func(*dbq.Queries) error, c closing) (Request, error) {
	r, err := s.inTx(ctx, func(tx pgx.Tx) (Request, error) { return endMember(ctx, tx, id, mine, may, c) })
	if err != nil {
		return Request{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, cleanUpWait)
	defer cancel()
	for more := true; more && err == nil; {
		err = dbx.System(ctx, s.cfg.Pool, dbx.ReasonSupport, func(tx pgx.Tx) (err error) {
			more, err = s.cfg.Sessions.TerminateSupportSessions(ctx, tx, r.OrgID, r.ID, reasonEnded)
			return err
		})
	}
	if err != nil { // SessionsLeft finds them
		slog.WarnContext(ctx, "support access: its sessions are left to the job", "request_id", r.ID, "err", err)
	}
	closed, err := s.inTx(ctx, func(tx pgx.Tx) (Request, error) {
		r, err := take(ctx, tx, id, caller, mine)
		if err != nil {
			return Request{}, err
		}
		return s.close(ctx, tx, r, c)
	})
	if err == nil {
		return closed, nil
	}
	if !errors.Is(err, ErrNotActive) { // else somebody else has closed it
		slog.WarnContext(ctx, "support access: the clean-up is left to the job", "request_id", r.ID, "err", err) // DueRequests finds it
	}
	if r.Status == statusActive { // over before by itself
		return Request{}, ErrNotActive
	}
	return r, nil
}

// endMember is the first step of endAccess and returns the request as it is then: with
// the status of c. When the access was over before by itself (its time, or the person
// lost the right to it) it waits for nobody and changes nothing, and the request comes
// back as active: only the second step closes it. When an owner or the person was first,
// it is ErrNotActive.
func endMember(ctx context.Context, tx pgx.Tx, id uuid.UUID, mine func(Request) bool, may func(*dbq.Queries) error, c closing) (Request, error) {
	q := dbq.New(tx)
	row, err := q.GetRequest(ctx, id)
	r := fromRow(row)
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && !mine(r):
		return Request{}, errNoRequest
	case err != nil:
		return Request{}, err
	case r.Status == statusPending:
		return Request{}, errPending
	case r.Status != statusActive:
		return Request{}, ErrNotActive
	}
	lasts, err := goesOn(ctx, q, r.ID)
	if err == nil && lasts {
		if err = q.QueueForEnd(ctx, dbq.QueueForEndParams{OrgID: r.OrgID, UserID: *r.RequestedBy}); err == nil {
			lasts, err = goesOn(ctx, q, r.ID)
		}
	}
	if err == nil && may != nil {
		err = may(q)
	}
	if err != nil {
		return Request{}, err
	}
	if !lasts {
		return r, nil
	}
	over, err := q.EndMember(ctx, dbq.EndMemberParams{OrgID: r.OrgID, UserID: *r.RequestedBy, RequestID: &r.ID, Reason: c.status})
	if err != nil {
		return Request{}, err
	}
	r.Status, r.ExpiresAt, c.at = c.status, over, over
	return r, c.write(ctx, tx, r)
}

// goesOn reports whether the access of the request id still goes on; ErrNotActive: an
// owner or the person has ended it.
func goesOn(ctx context.Context, q *dbq.Queries, id uuid.UUID) (bool, error) {
	now, err := q.AccessNow(ctx, &id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err == nil && toldEnd(now.Lost):
		return false, ErrNotActive
	}
	return now.Lasts, err
}
