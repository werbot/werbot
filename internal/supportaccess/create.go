package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// NewRequest is what a person asks for. Emergency starts the access at once, without
// an owner.
type NewRequest struct {
	OrgID, RequestedBy uuid.UUID
	Reason, Ticket     string
	Role               string // principal.RoleAdmin or RoleMember
	Duration           time.Duration
	Emergency          bool

	msp *mspEntry // of an admin of the parent organization (EnterMSP); nil: support of the installation
}

// atOnce reports whether the access starts without an owner's approval.
func (in NewRequest) atOnce() bool { return in.Emergency || in.standing() }

// RequestAccess is Create for the caller, an instance admin, who is in.RequestedBy
// whatever it was, at most RequestLimit times within RequestWindow for one
// organization. The audit log of the installation gets the event too, without the
// reason: that is for the organization. Nothing leaves before the commit. After an
// error of it there is no access, except when the connection broke meanwhile: then
// there may be one, with its events and emails, and another try is ErrOpenRequest.
func (s *Service) RequestAccess(ctx context.Context, in NewRequest) (Request, error) {
	if err := principal.RequireInstanceAdmin(ctx); err != nil {
		return Request{}, err
	}
	p, _ := principal.From(ctx)
	in.RequestedBy = p.UserID
	return s.counted(ctx, in, func(tx pgx.Tx) (Request, error) {
		// Once more, under the lock: an emergency access has no other check of it.
		if _, err := dbq.New(tx).LockInstanceAdmin(ctx, in.RequestedBy); errors.Is(err, pgx.ErrNoRows) {
			return Request{}, fmt.Errorf("instance admin required: %w", apperr.ErrPermissionDenied)
		} else if err != nil {
			return Request{}, err
		}
		return s.createTold(ctx, tx, in)
	})
}

// counted runs fn, which makes the request in, in a transaction of its own (about) when
// the person has not asked too often (RequestLimit).
func (s *Service) counted(ctx context.Context, in NewRequest, fn func(tx pgx.Tx) (Request, error)) (Request, error) {
	// It commits on its own, before the transaction: a refused request counts.
	ok, err := rate.Allow(ctx, s.cfg.Pool, "support_request:"+in.RequestedBy.String()+":"+in.OrgID.String(), RequestLimit, RequestWindow)
	if err != nil {
		return Request{}, err
	}
	if !ok {
		return Request{}, ErrTooManyRequests
	}
	s.endOver(ctx, in.OrgID, in.RequestedBy)
	return s.about(ctx, in.OrgID, in.RequestedBy, fn)
}

// createTold is Create with the event in the audit log of the installation.
func (s *Service) createTold(ctx context.Context, tx pgx.Tx, in NewRequest) (Request, error) {
	out, err := s.Create(ctx, tx, in)
	if err != nil {
		return Request{}, err
	}
	return out, auditInstance(ctx, tx, out, out.RequestedBy, requestVerb(out), txStart, terms(out))
}

// Create makes the request in and tells the enabled owners, in the caller's tx, which
// runs as werbot_system; an emergency request and one of a parent organization that needs
// no approval start at once (start). It takes the locks of its transaction in the order
// account, organization, membership, request.
// Whether the person may support the organization at all is for the caller to check.
func (s *Service) Create(ctx context.Context, tx pgx.Tx, in NewRequest) (Request, error) {
	in.Reason, in.Ticket = strings.TrimSpace(in.Reason), strings.TrimSpace(in.Ticket)
	if err := in.check(); err != nil {
		return Request{}, err
	}
	who, err := lock(ctx, tx, in.OrgID, in.RequestedBy)
	if err != nil {
		return Request{}, err
	}
	if err := in.readMSP(ctx, tx); err != nil {
		return Request{}, err
	}
	if err := s.closeExpired(ctx, tx, in.OrgID, in.RequestedBy); err != nil {
		return Request{}, err
	}
	orgName, owners, err := s.admitted(ctx, tx, in)
	if err != nil {
		return Request{}, err
	}
	r, err := insert(ctx, tx, in, who)
	if err != nil {
		return Request{}, err
	}
	r.Standing = in.standing()
	data := terms(r)
	data["reason"] = r.Reason
	if err := audit(ctx, tx, r, r.RequestedBy, requestVerb(r), txStart, data); err != nil {
		return Request{}, err
	}
	if in.atOnce() {
		if r, err = s.start(ctx, tx, r.OrgID, in.RequestedBy, r.Role, r.Duration, r.Reason, r.ID, nil); err != nil {
			return Request{}, err
		}
	}
	r.OrgName = orgName
	return r, s.notify(ctx, tx, r, owners)
}

// admitted reads, under the locks of lock, what decides about in (admit), and returns
// the name of the organization and its enabled owners.
func (s *Service) admitted(ctx context.Context, tx pgx.Tx, in NewRequest) (orgName string, owners []dbq.EnabledOwnersRow, err error) {
	q := dbq.New(tx)
	facts, err := q.RequestFacts(ctx, dbq.RequestFactsParams{OrgID: in.OrgID, RequestedBy: in.RequestedBy})
	if err != nil {
		return "", nil, err
	}
	if owners, err = q.EnabledOwners(ctx, in.OrgID); err != nil {
		return "", nil, err
	}
	if err := s.admit(in, facts, len(owners)); err != nil || !in.Emergency {
		return facts.Name, owners, err
	}
	return facts.Name, owners, emergencyOpen(ctx, tx, in.OrgID)
}

// emergencyOpen refuses an emergency access to orgID within 24 hours of the start of
// the last one and of the last denial by an owner, whoever asked, and says until when.
// tx has the lock of the organization.
func emergencyOpen(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	block, err := dbq.New(tx).EmergencyBlock(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	refusal := ErrEmergencyUsed
	if block.Denied {
		refusal = ErrEmergencyDenied
	}
	next := block.Until.UTC().Truncate(time.Second).Add(time.Second)
	return fmt.Errorf("possible again at %s: %w", next.Format(time.RFC3339), refusal)
}

// insert stores in as a request that waits for its decision.
func insert(ctx context.Context, tx pgx.Tx, in NewRequest, who dbq.LockRequesterRow) (Request, error) {
	row, err := dbq.New(tx).InsertRequest(ctx, dbq.InsertRequestParams{OrgID: in.OrgID, RequestedBy: &in.RequestedBy, RequesterName: shownName(who),
		RequesterEmail: who.Email, Reason: in.Reason, Ticket: in.Ticket, Role: in.Role, DurationSecs: in.Duration.Seconds(),
		Emergency: in.Emergency, MspName: in.mspName(), DecisionSecs: DecisionTTL.Seconds()})
	if errors.Is(err, pgx.ErrNoRows) {
		return Request{}, ErrOpenRequest
	}
	return fromRow(row), err
}

// admit refuses in by what the database says about the person and the organization.
func (s *Service) admit(in NewRequest, facts dbq.RequestFactsRow, owners int) error {
	switch {
	case facts.IsMember:
		return ErrAlreadyMember
	case !facts.HasFactor:
		return ErrNoMFAFactor
	case !in.atOnce():
		return nil
	case in.Emergency && !facts.EmergencyAllowed:
		return ErrEmergencyDisabled
	case !s.cfg.MailDelivery:
		return ErrNoMailDelivery
	case owners == 0:
		return ErrNoOwner
	}
	return nil
}

// check refuses fields that the table would refuse or that a reader cannot see.
func (in NewRequest) check() error {
	if err := checkTerms(in.Role, in.Duration); err != nil {
		return err
	}
	switch n := utf8.RuneCountInString(in.Reason); {
	case in.Emergency && in.Duration > MaxEmergency:
		return invalid("duration of an emergency access must be at most " + short(MaxEmergency))
	case n < 10 || n > 1000:
		return invalid("reason must have 10 to 1000 characters")
	case utf8.RuneCountInString(in.Ticket) > 256:
		return invalid("ticket must have at most 256 characters")
	case !readable(in.Reason):
		return invalid("reason must be text without control or invisible characters")
	case !readable(in.Ticket):
		return invalid("ticket must be text without control or invisible characters")
	}
	return nil
}

// checkTerms refuses a role and a duration that no access has.
func checkTerms(role string, d time.Duration) error {
	switch {
	case role != principal.RoleAdmin && role != principal.RoleMember:
		return invalid("role must be admin or member")
	case d < MinDuration || d > MaxDuration:
		return invalid("duration must be from " + short(MinDuration) + " to " + short(MaxDuration))
	}
	return nil
}

func invalid(what string) error { return fmt.Errorf("%s: %w", what, apperr.ErrInvalidArgument) }
