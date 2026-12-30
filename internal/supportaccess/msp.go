package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// MSPEntry is what UserID, an owner or admin of the organization ParentID, asks for: to
// work as an admin in OrgID, a child of it, for Duration. The owners of the child read
// Reason.
type MSPEntry struct {
	OrgID, ParentID, UserID uuid.UUID
	Reason                  string
	Duration                time.Duration
}

var (
	errNoChild     = fmt.Errorf("organization not found: %w", apperr.ErrNotFound) // as orgstate says it of one that does not exist
	errParentAdmin = fmt.Errorf("owner or admin role in the parent organization required: %w", apperr.ErrPermissionDenied)
)

// EnterMSP is RequestAccess for an admin of the parent organization. The setting
// msp_access of the child decides what it does: the request waits for an owner, or with
// "standing" the access starts at once (Request.Standing) and the owners are told, except
// within MSPApprovalAfter of a denial or a revocation by an owner. An access that starts at
// once needs an owner who hears of it, as an emergency access does. Another organization
// than a child of the parent is apperr.ErrNotFound, and nothing is counted, locked or
// written for it, nor for a reason or a duration that is refused. The audit log of the
// parent gets an event too (auditParent).
//
// The caller has checked that the person is signed in to the parent with a session that can
// open another organization, is no agent and no support there, and passed a fresh second
// factor. The error of the commit is as in RequestAccess.
func (s *Service) EnterMSP(ctx context.Context, e MSPEntry) (Request, error) {
	entry := &mspEntry{parent: e.ParentID}
	in := NewRequest{OrgID: e.OrgID, RequestedBy: e.UserID, Reason: strings.TrimSpace(e.Reason), Role: principal.RoleAdmin, Duration: e.Duration, msp: entry}
	if err := in.check(); err != nil {
		return Request{}, err
	}
	if err := dbx.System(ctx, s.cfg.Pool, dbx.ReasonSupport, func(tx pgx.Tx) error { return entry.readParent(ctx, tx, in) }); err != nil {
		return Request{}, err
	}
	return s.counted(ctx, in, func(tx pgx.Tx) (Request, error) {
		out, err := s.createTold(ctx, tx, in) // it reads the parent again, under the locks
		if err != nil {
			return Request{}, err
		}
		return out, auditParent(ctx, tx, e, out)
	})
}

// auditParent writes msp.child.enter about r to the audit log of the parent. The person is
// no support there, so the event does not have the mark of one, and counts them as active.
func auditParent(ctx context.Context, tx pgx.Tx, e MSPEntry, r Request) error {
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &e.ParentID, ActorUserID: &e.UserID, ActorKind: auditlog.ActorKind(&e.UserID),
		Action: "msp.child.enter", TargetType: "organization", TargetID: r.OrgID.String(), IP: clientip.From(ctx),
		Data: map[string]any{"child_id": r.OrgID, "name": r.OrgName, "request_id": r.ID, "mode": r.mode(), "duration": r.Duration.String()}})
}

// mspEntry is the part of a request that an admin of the organization parent makes.
type mspEntry struct {
	parent   uuid.UUID
	name     string // of parent
	standing bool   // no approval is needed
}

func (in NewRequest) standing() bool { return in.msp != nil && in.msp.standing }

func (in NewRequest) mspName() string {
	if in.msp == nil {
		return ""
	}
	return in.msp.name
}

// readMSP reads what decides about an entry of the parent organization, under the locks of
// lock; it does nothing for support of the installation.
func (in NewRequest) readMSP(ctx context.Context, tx pgx.Tx) error {
	if in.msp == nil {
		return nil
	}
	if err := in.msp.readParent(ctx, tx, in); err != nil {
		return err
	}
	if err := parentOpen(ctx, tx, in.msp.parent); err != nil {
		return err
	}
	q := dbq.New(tx)
	standing, err := q.MSPStanding(ctx, in.OrgID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !standing {
		return nil
	}
	if err != nil {
		return err
	}
	refused, err := q.MSPRefused(ctx, dbq.MSPRefusedParams{OrgID: in.OrgID, WithinSecs: MSPApprovalAfter.Seconds()})
	in.msp.standing = err == nil && !refused
	return err
}

// readParent refuses in unless its organization is a child of e.parent and the person an
// enabled owner or admin there.
func (e *mspEntry) readParent(ctx context.Context, tx pgx.Tx, in NewRequest) error {
	parent, err := dbq.New(tx).MSPParent(ctx, dbq.MSPParentParams{OrgID: in.OrgID, UserID: in.RequestedBy})
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && parent.ID != e.parent:
		return errNoChild
	case err != nil:
		return err
	case !parent.Admin:
		return errParentAdmin
	}
	e.name = parent.Name
	return nil
}
