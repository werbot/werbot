package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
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
// (access_lost), whoever closes it. It locks no organization, so an access ends in every
// state of it.
func (s *Service) close(ctx context.Context, tx pgx.Tx, r Request, c closing) (Request, error) {
	var over *time.Time
	switch r.Status {
	case statusPending:
	case statusActive:
		var err error
		if over, c.lost, err = s.removeMember(ctx, tx, r); err != nil {
			return Request{}, err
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
	if err := audit(ctx, tx, r, c.by, c.verb, c.data()); err != nil || !c.both {
		return r, err
	}
	return r, auditInstance(ctx, tx, r, c.by, c.verb, c.data())
}

// removeMember removes the temporary membership of r and returns when the access that it
// gave was over and why (CloseRequest, closing.lost); nil: the membership is gone.
func (s *Service) removeMember(ctx context.Context, tx pgx.Tx, r Request) (over *time.Time, lost string, err error) {
	m, err := dbq.New(tx).LockTemporaryMember(ctx, dbq.LockTemporaryMemberParams{OrgID: r.OrgID, UserID: *r.RequestedBy, RequestID: &r.ID})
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
	return s.inTx(ctx, func(tx pgx.Tx) (Request, error) {
		r, err := take(ctx, tx, id, p.UserID, func(r Request) bool { return r.RequestedBy != nil && *r.RequestedBy == p.UserID })
		if err != nil {
			return Request{}, err
		}
		c := closing{status: "ended", verb: "end", by: &p.UserID, reason: "ended", both: true}
		if r.Status == statusPending {
			c = closing{status: "expired", verb: "withdraw", by: &p.UserID, both: true}
		}
		return s.close(ctx, tx, r, c)
	})
}

// AccountDeleted ends the active access of userID in every organization and lets the
// requests that wait expire, before the account is deleted in tx
// (identity.DeprovisionDeps.EndSupportAccess), which has the locks of the account and
// of the owners of its organizations.
func (s *Service) AccountDeleted(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	rows, err := dbq.New(tx).OpenRequests(ctx, dbq.OpenRequestsParams{RequestedBy: &userID})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := s.close(ctx, tx, fromRow(row), deleted(row.Status, "account_deleted")); err != nil {
			return err
		}
	}
	return nil
}

// deleted is the end of an open request with status whose account or organization is
// being deleted. No owner has denied a pending one, so it expires.
func deleted(status, reason string) closing {
	c := byTheSystem(status, reason)
	c.reason = reason
	return c
}

// closeExpired closes the request of userID in orgID whose time is over, when nobody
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
	_, err = s.close(ctx, tx, fromRow(row), byTheSystem(row.Status, "expired"))
	return err
}

// byTheSystem is the end of a request with status that nobody asks for: a pending one
// expires, an access ends for reason.
func byTheSystem(status, reason string) closing {
	if status == statusPending {
		return closing{status: "expired", verb: "expire"}
	}
	return closing{status: "ended", verb: "end", reason: reason}
}
