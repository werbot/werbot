package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// The decisions of an owner. Each one checks itself that p is a person, no support and
// an enabled owner of p.OrgID, once more under the lock of that membership (Revoke after
// its wait, without the lock); a request of another organization is apperr.ErrNotFound.
// That the second factor of p is fresh is for the caller to check.

// The decisions, by the verb of their event.
const (
	approve = "approve"
	deny    = "deny"
)

// errNotOwner refuses a decision of anybody but an owner.
var errNotOwner = fmt.Errorf("owner role required: %w", apperr.ErrPermissionDenied)

// Approve starts the access of the pending request id with the role and the duration
// that it asks for. The requester must still be an instance admin, or an owner or admin of
// the parent organization that asks (Request.MSPName), with a second factor. An
// organization that is being deleted refuses, a suspended one does not.
func (s *Service) Approve(ctx context.Context, p principal.Principal, id uuid.UUID) (Request, error) {
	return s.decide(ctx, p, id, approve, func(tx pgx.Tx, r Request) (Request, error) {
		if r.Status != statusPending {
			return Request{}, ErrNotPending
		}
		requester := *r.RequestedBy // there is one while the request is open
		if err := stillAllowed(ctx, tx, r, requester); err != nil {
			return Request{}, err
		}
		if err := audit(ctx, tx, r, &p.UserID, approve, txStart, nil); err != nil {
			return Request{}, err
		}
		return s.start(ctx, tx, r.OrgID, requester, r.Role, r.Duration, r.Reason, r.ID, &p.UserID)
	})
}

// Deny refuses the pending request id, and with it every emergency access to the
// organization for a day, or every entry of the parent organization without an approval
// (MSPApprovalAfter): it has the lock under which one starts. An organization that
// is being deleted refuses, as nothing can start there.
func (s *Service) Deny(ctx context.Context, p principal.Principal, id uuid.UUID) (Request, error) {
	return s.decide(ctx, p, id, deny, func(tx pgx.Tx, r Request) (Request, error) {
		if r.Status != statusPending {
			return Request{}, ErrNotPending
		}
		return s.close(ctx, tx, r, closing{status: "denied", verb: deny, by: &p.UserID})
	})
}

// decideWait is how long a decision or a new request takes from its first statement to its
// last one: it has the account of the requester for no longer.
const decideWait = 2 * time.Second

// about runs fn, which decides about a request of requester to org or makes one, within
// decideWait, one at a time for each organization and in the queue of the requester
// (orgstate.QueueDecision): such a transaction has the account while it waits for others,
// and whoever takes the right of an instance admin away waits for that account. The next
// one of org waits without a connection (dbx.ErrNoPlace), and those of other organizations
// do not wait for it. What ends an access waits for no place and in no such queue. fn reads
// what it decides by: the call can have waited.
func (s *Service) about(ctx context.Context, org, requester uuid.UUID, fn func(tx pgx.Tx) (Request, error)) (out Request, err error) {
	err = s.deciding.Do(ctx, []uuid.UUID{org}, func() error {
		out, err = s.inTx(ctx, func(tx pgx.Tx) (Request, error) {
			tx = dbx.Within(tx, decideWait)
			if err := orgstate.QueueDecision(ctx, tx, requester); err != nil {
				return Request{}, err
			}
			return fn(tx)
		})
		return err
	})
	return out, err
}

// decide runs fn with the request id of p's organization for p, an owner of it, in a
// place of that organization (about), under the locks of both accounts and those of
// lockDecision.
func (s *Service) decide(ctx context.Context, p principal.Principal, id uuid.UUID, decision string, fn func(tx pgx.Tx, r Request) (Request, error)) (Request, error) {
	if !decides(p) {
		return Request{}, errNotOwner
	}
	mine := func(r Request) bool { return r.OrgID == p.OrgID }
	r, err := s.inTx(ctx, func(tx pgx.Tx) (Request, error) { return read(ctx, tx, id, mine) })
	if err != nil {
		return Request{}, err
	}
	if r.RequestedBy == nil { // the account is deleted, and the request closed with it
		return Request{}, ErrNotPending
	}
	return s.about(ctx, r.OrgID, *r.RequestedBy, func(tx pgx.Tx) (Request, error) {
		r, err := take(ctx, tx, id, p.UserID, mine)
		if err != nil {
			return Request{}, err
		}
		if err := lockDecision(ctx, tx, p, r, decision); err != nil {
			return Request{}, err
		}
		return fn(tx, r)
	})
}

// decides reports whether p may decide, as far as p tells.
func decides(p principal.Principal) bool {
	return p.Role == principal.RoleOwner && !p.IsAgent() && p.SupportRequestID == nil
}

// lockDecision locks what the decision of p about r needs after the accounts, in the
// order of lock: the organization, then the membership of p and, for approve, the
// requester's own ones. It refuses when p is no owner any more or the requester may
// support nobody.
func lockDecision(ctx context.Context, tx pgx.Tx, p principal.Principal, r Request, decision string) error {
	if err := orgstate.LockNotDeleted(ctx, tx, r.OrgID); err != nil {
		return err
	}
	var requester *uuid.UUID
	if decision == approve {
		requester = r.RequestedBy
	}
	owner, own, err := lockMemberships(ctx, tx, r.OrgID, p.UserID, requester)
	switch {
	case err != nil:
		return err
	case !owner:
		return errNotOwner
	case requester != nil && !own:
		return ErrNoOwnOrg
	}
	return nil
}

// inTx runs fn as werbot_system. An error of the commit is an error too: then nothing
// has changed.
func (s *Service) inTx(ctx context.Context, fn func(tx pgx.Tx) (Request, error)) (out Request, err error) {
	err = dbx.System(ctx, s.cfg.Pool, dbx.ReasonSupport, func(tx pgx.Tx) (err error) {
		out, err = fn(tx)
		return err
	})
	if err != nil {
		return Request{}, err
	}
	return out, nil
}

// take locks the accounts of the requester of id and of caller and returns the request
// as it is then. Whoever changes the status of a request has the lock of the requester,
// so it stays until tx ends. A request that is not mine is apperr.ErrNotFound, and
// nothing is locked.
func take(ctx context.Context, tx pgx.Tx, id, caller uuid.UUID, mine func(Request) bool) (Request, error) {
	r, err := read(ctx, tx, id, mine)
	if err != nil || r.RequestedBy == nil {
		return r, err
	}
	if err := dbq.New(tx).LockAccounts(ctx, []uuid.UUID{caller, *r.RequestedBy}); err != nil {
		return Request{}, err
	}
	return read(ctx, tx, id, mine)
}

// read returns the request id; one that is not mine is apperr.ErrNotFound.
func read(ctx context.Context, tx pgx.Tx, id uuid.UUID, mine func(Request) bool) (Request, error) {
	row, err := dbq.New(tx).GetRequest(ctx, id)
	r := fromRow(row)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !mine(r) {
		return Request{}, errNoRequest
	}
	return r, err
}

var errNoRequest = fmt.Errorf("support request not found: %w", apperr.ErrNotFound)

// stillAllowed refuses a requester who has lost what a new request such as r asks for. tx
// has the locks of the account and of the memberships.
func stillAllowed(ctx context.Context, tx pgx.Tx, r Request, requester uuid.UUID) error {
	if err := stillAdmin(ctx, tx, r, requester); err != nil {
		return err
	}
	facts, err := dbq.New(tx).RequestFacts(ctx, dbq.RequestFactsParams{OrgID: r.OrgID, RequestedBy: requester})
	if err == nil && !facts.HasFactor {
		err = ErrNoMFAFactor
	}
	return err
}

// stillAdmin refuses a requester who does not have the role any more by which r was made:
// that of an instance admin says nothing about the parent organization, nor the other way
// round.
func stillAdmin(ctx context.Context, tx pgx.Tx, r Request, requester uuid.UUID) error {
	if r.MSPName != "" {
		parent, err := dbq.New(tx).MSPParent(ctx, dbq.MSPParentParams{OrgID: r.OrgID, UserID: requester})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !parent.Admin {
			return ErrNotParentAdmin
		}
		return err
	}
	_, err := dbq.New(tx).LockInstanceAdmin(ctx, requester)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotAdmin
	}
	return err
}
