package supportaccess

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// The decisions of an owner. Each one checks itself that p is a person, no support
// and an enabled owner of p.OrgID, once more under the lock of that membership; a
// request of another organization is apperr.ErrNotFound. That the second factor of p
// is fresh is for the caller to check.

// The decisions, by the verb of their event.
const (
	approve = "approve"
	deny    = "deny"
	revoke  = "revoke"
)

// errNotOwner refuses a decision of anybody but an owner.
var errNotOwner = fmt.Errorf("owner role required: %w", apperr.ErrPermissionDenied)

// Approve starts the access of the pending request id with the role and the duration
// that it asks for. The requester must still be an instance admin with a second
// factor. An organization that is being deleted refuses, a suspended one does not.
func (s *Service) Approve(ctx context.Context, p principal.Principal, id uuid.UUID) (Request, error) {
	return s.decide(ctx, p, id, approve, func(tx pgx.Tx, r Request) (Request, error) {
		if r.Status != statusPending {
			return Request{}, ErrNotPending
		}
		requester := *r.RequestedBy // there is one while the request is open
		if err := stillAllowed(ctx, tx, r.OrgID, requester); err != nil {
			return Request{}, err
		}
		if err := audit(ctx, tx, r, &p.UserID, approve, nil); err != nil {
			return Request{}, err
		}
		if _, err := s.start(ctx, tx, r.OrgID, requester, r.Role, r.Duration, r.Reason, r.ID); err != nil {
			return Request{}, err
		}
		row, err := dbq.New(tx).RecordApproval(ctx, dbq.RecordApprovalParams{ID: r.ID, DecidedBy: &p.UserID})
		return fromRow(row), err
	})
}

// Deny refuses the pending request id, and with it every emergency access to the
// organization for a day: it has the lock under which one starts. An organization that
// is being deleted refuses, as nothing can start there.
func (s *Service) Deny(ctx context.Context, p principal.Principal, id uuid.UUID) (Request, error) {
	return s.decide(ctx, p, id, deny, func(tx pgx.Tx, r Request) (Request, error) {
		if r.Status != statusPending {
			return Request{}, ErrNotPending
		}
		return s.close(ctx, tx, r, closing{status: "denied", verb: deny, by: &p.UserID})
	})
}

// Revoke ends the active access id at once, in every state of the organization.
func (s *Service) Revoke(ctx context.Context, p principal.Principal, id uuid.UUID) (Request, error) {
	return s.decide(ctx, p, id, revoke, func(tx pgx.Tx, r Request) (Request, error) {
		if r.Status != statusActive {
			return Request{}, ErrNotActive
		}
		return s.close(ctx, tx, r, closing{status: "revoked", verb: revoke, by: &p.UserID})
	})
}

// decide runs fn with the request id of p's organization for p, an owner of it, under
// the locks of both accounts and those of lockDecision.
func (s *Service) decide(ctx context.Context, p principal.Principal, id uuid.UUID, decision string, fn func(tx pgx.Tx, r Request) (Request, error)) (Request, error) {
	if p.Role != principal.RoleOwner || p.IsAgent() || p.SupportRequestID != nil {
		return Request{}, errNotOwner
	}
	return s.inTx(ctx, func(tx pgx.Tx) (Request, error) {
		r, err := take(ctx, tx, id, p.UserID, func(r Request) bool { return r.OrgID == p.OrgID })
		if err != nil {
			return Request{}, err
		}
		if err := lockDecision(ctx, tx, p, r, decision); err != nil {
			return Request{}, err
		}
		return fn(tx, r)
	})
}

// lockDecision locks what the decision of p about r needs after the accounts, in the
// order of lock: the organization, but for revoke, then the membership of p and, for
// approve, the requester's own ones. It refuses when p is no owner any more or the
// requester may support nobody.
func lockDecision(ctx context.Context, tx pgx.Tx, p principal.Principal, r Request, decision string) error {
	if decision != revoke {
		if err := orgstate.LockNotDeleted(ctx, tx, r.OrgID); err != nil {
			return err
		}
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
	q := dbq.New(tx)
	read := func() (Request, error) {
		row, err := q.GetRequest(ctx, id)
		r := fromRow(row)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !mine(r) {
			return Request{}, errNoRequest
		}
		return r, err
	}
	r, err := read()
	if err != nil || r.RequestedBy == nil {
		return r, err
	}
	if err := q.LockAccounts(ctx, []uuid.UUID{caller, *r.RequestedBy}); err != nil {
		return Request{}, err
	}
	return read()
}

var errNoRequest = fmt.Errorf("support request not found: %w", apperr.ErrNotFound)

// stillAllowed refuses a requester who has lost what a new request asks for. tx has
// the lock of the account.
func stillAllowed(ctx context.Context, tx pgx.Tx, orgID, requester uuid.UUID) error {
	q := dbq.New(tx)
	if _, err := q.LockInstanceAdmin(ctx, requester); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotAdmin
	} else if err != nil {
		return err
	}
	facts, err := q.RequestFacts(ctx, dbq.RequestFactsParams{OrgID: orgID, RequestedBy: requester})
	if err == nil && !facts.HasFactor {
		err = ErrNoMFAFactor
	}
	return err
}
