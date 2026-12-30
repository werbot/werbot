package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// closing is how an open request is closed.
type closing struct {
	status string     // denied, expired, ended or revoked
	verb   string     // of the event support_access.<verb>
	by     *uuid.UUID // the actor of the event; nil: the system
	reason string     // in the event; "": none
	lost   string     // why the access was over before somebody closed it; "": it was not
	both   bool       // the event goes to the audit log of the installation too
	told   bool       // the event is written already
	at     time.Time  // of the event (audit)
}

func (c closing) data() map[string]any {
	data := map[string]any{}
	if c.reason != "" {
		data["reason"] = c.reason
	}
	if c.lost != "" && c.lost != c.reason {
		data["access_lost"] = c.lost
	}
	return data
}

// close closes the open request r in tx, which has the lock of the account of the
// requester (take): the membership with its sign-ins and live sessions first, then the
// request, and writes the event to the audit log of the organization. An access that was
// over before (support_access_over) keeps that end, and the event says why
// (access_lost), whoever closes it. One that an owner or the person has ended is closed
// as they did it (endAccess). It locks no organization, so an access ends in every state
// of it.
func (s *Service) close(ctx context.Context, tx pgx.Tx, r Request, c closing) (Request, error) {
	var over *time.Time
	switch r.Status {
	case statusPending:
	case statusActive:
		var err error
		if over, c.lost, err = s.removeMember(ctx, tx, r); err != nil {
			return Request{}, err
		}
		if toldEnd(c.lost) {
			c = closing{status: c.lost, told: true}
		}
	default:
		return Request{}, ErrNotActive
	}
	row, err := dbq.New(tx).CloseRequest(ctx, dbq.CloseRequestParams{ID: r.ID, Was: r.Status, Status: c.status, Over: over, ClosedBy: c.by})
	if errors.Is(err, pgx.ErrNoRows) {
		return Request{}, ErrNotActive
	}
	if err != nil {
		return Request{}, err
	}
	r = fromRow(row)
	return r, c.write(ctx, tx, r)
}

// write writes the event of c about r, unless it is written already.
func (c closing) write(ctx context.Context, tx pgx.Tx, r Request) error {
	if c.told {
		return nil
	}
	if err := audit(ctx, tx, r, c.by, c.verb, c.at, c.data()); err != nil || !c.both {
		return err
	}
	return auditInstance(ctx, tx, r, c.by, c.verb, c.at, c.data())
}

// toldEnd reports whether lost, the reason of a disabled temporary membership, is an end
// by endAccess, whose event is written.
func toldEnd(lost string) bool { return lost == statusRevoked || lost == statusEnded }

// removeMember removes the temporary membership of r and returns when the access that it
// gave was over and why (CloseRequest, closing.lost); nil: the membership is gone.
func (s *Service) removeMember(ctx context.Context, tx pgx.Tx, r Request) (over *time.Time, lost string, err error) {
	q := dbq.New(tx)
	if err := q.QueueForEnd(ctx, dbq.QueueForEndParams{OrgID: r.OrgID, UserID: *r.RequestedBy}); err != nil {
		return nil, "", err
	}
	m, err := q.LockTemporaryMember(ctx, dbq.LockTemporaryMemberParams{OrgID: r.OrgID, UserID: *r.RequestedBy, RequestID: &r.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return &m.Over, m.Lost, s.cfg.Identity.RemoveSupportMember(ctx, tx, r.OrgID, *r.RequestedBy, r.ID)
}

// End ends the active access id of p, or takes back a request of p that is still
// pending: it is then expired, and the event is support_access.withdraw. Both audit
// logs, of the organization and of the installation, get the event by p. It needs
// neither a second factor nor the right of an instance admin, as it only takes access
// away, and it works in every state of the organization. A request of somebody else is
// apperr.ErrNotFound; an agent of p is refused.
func (s *Service) End(ctx context.Context, p principal.Principal, id uuid.UUID) (Request, error) {
	if p.IsAgent() {
		return Request{}, fmt.Errorf("agents may not end support access: %w", apperr.ErrPermissionDenied)
	}
	mine := func(r Request) bool { return r.RequestedBy != nil && *r.RequestedBy == p.UserID }
	r, err := s.endAccess(ctx, id, p.UserID, mine, nil, closing{status: statusEnded, verb: "end", by: &p.UserID, reason: "ended", both: true})
	if !errors.Is(err, errPending) {
		return r, err
	}
	return s.inTx(ctx, func(tx pgx.Tx) (Request, error) {
		r, err := take(ctx, tx, id, p.UserID, mine)
		if err == nil && r.Status != statusPending {
			err = ErrNotActive
		}
		if err != nil {
			return Request{}, err
		}
		return s.close(ctx, tx, r, closing{status: "expired", verb: "withdraw", by: &p.UserID, both: true})
	})
}

// accountDeleted is why an access and a request are over whose account is deleted.
const accountDeleted = "account_deleted"

// AccountDeleted ends the active access of userID in every organization and lets the
// requests that wait expire, before the account is deleted in tx
// (identity.DeprovisionDeps.EndSupportAccess), which has the locks of the account and
// of the owners of its organizations.
func (s *Service) AccountDeleted(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	q := dbq.New(tx)
	if err := q.EndEverywhere(ctx, dbq.EndEverywhereParams{UserID: userID, Reason: accountDeleted}); err != nil {
		return err
	}
	rows, err := q.OpenRequests(ctx, dbq.OpenRequestsParams{RequestedBy: &userID})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := s.close(ctx, tx, fromRow(row), deleted(row.Status, accountDeleted)); err != nil {
			return err
		}
	}
	return nil
}

// deleted is the end of an open request with status whose account or organization is
// being deleted, or whose organization is being detached from its parent. No owner has
// denied a pending one, so it expires.
func deleted(status, reason string) closing {
	c := byTheSystem(status, reason)
	c.reason = reason
	return c
}

// closeExpired closes the request of userID in orgID that is over, when nobody
// has done it yet: it would keep the person from asking again. An access ends with
// it. tx has the locks of lock.
func (s *Service) closeExpired(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) error {
	row, err := dbq.New(tx).ExpiredRequest(ctx, dbq.ExpiredRequestParams{OrgID: orgID, RequestedBy: &userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.close(ctx, tx, fromRow(row.SupportAccessRequest), byTheSystem(row.SupportAccessRequest.Status, row.Reason))
	return err
}

// endOver is closeExpired before the transaction of a new request, a portion of the live
// sessions at a time: that one has no time for very many of them (decideWait). What it
// does not get done is left to closeExpired.
func (s *Service) endOver(ctx context.Context, orgID, userID uuid.UUID) {
	ctx, cancel := context.WithTimeout(ctx, requestWait)
	defer cancel()
	var over dbq.ExpiredRequestRow
	err := dbx.System(ctx, s.cfg.Pool, dbx.ReasonSupport, func(tx pgx.Tx) (err error) {
		over, err = dbq.New(tx).ExpiredRequest(ctx, dbq.ExpiredRequestParams{OrgID: orgID, RequestedBy: &userID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	for more := true; more && err == nil; {
		more, err = s.turn(ctx, orgID, over.SupportAccessRequest.ID)
	}
	if err != nil {
		slog.WarnContext(ctx, "support access: the old one is left to the new request", "org_id", orgID, "err", err)
	}
}

// byTheSystem is the end of a request with status that nobody asks for: a pending one
// expires, an access ends for reason.
func byTheSystem(status, reason string) closing {
	if status == statusPending {
		return closing{status: "expired", verb: "expire"}
	}
	return closing{status: statusEnded, verb: "end", reason: reason}
}
