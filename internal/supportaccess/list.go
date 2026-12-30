package supportaccess

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// List returns 200 requests with status ("": any), the open ones first and then the
// newest: those that p made in every organization when mine, else those of p's
// organization, for an owner or admin of it. A request that is over has its last status
// and end also before somebody closes it.
func (s *Service) List(ctx context.Context, p principal.Principal, mine bool, status string) ([]Request, error) {
	if mine {
		return s.ofPerson(ctx, p, dbq.ListRequestsParams{Status: status})
	}
	if !p.Manager() {
		return nil, apperr.ErrPermissionDenied
	}
	return s.ofOrg(ctx, p, dbq.ListRequestsParams{Status: status})
}

// Get returns the request id when p made it, or is an owner or admin of its
// organization; else it is apperr.ErrNotFound.
func (s *Service) Get(ctx context.Context, p principal.Principal, id uuid.UUID) (Request, error) {
	if p.Manager() {
		if found, err := s.ofOrg(ctx, p, dbq.ListRequestsParams{ID: &id}); err != nil || len(found) > 0 {
			return first(found), err
		}
	}
	found, err := s.ofPerson(ctx, p, dbq.ListRequestsParams{ID: &id})
	if err == nil && len(found) == 0 {
		err = errNoRequest
	}
	return first(found), err
}

func first(rs []Request) (r Request) {
	if len(rs) > 0 {
		r = rs[0]
	}
	return r
}

// ofPerson reads the requests of p in every organization, which row-level security
// would hide.
func (s *Service) ofPerson(ctx context.Context, p principal.Principal, arg dbq.ListRequestsParams) (out []Request, err error) {
	arg.OrgID, arg.RequestedBy = nil, &p.UserID
	err = dbx.System(ctx, s.cfg.Pool, dbx.ReasonSupport, func(tx pgx.Tx) (err error) {
		out, err = list(ctx, tx, arg)
		return err
	})
	return out, err
}

// ofOrg reads the requests to p's organization.
func (s *Service) ofOrg(ctx context.Context, p principal.Principal, arg dbq.ListRequestsParams) (out []Request, err error) {
	arg.OrgID, arg.RequestedBy = &p.OrgID, nil
	err = dbx.InOrg(ctx, s.cfg.Pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		out, err = list(ctx, tx, arg)
		return err
	})
	return out, err
}

func list(ctx context.Context, tx pgx.Tx, arg dbq.ListRequestsParams) ([]Request, error) {
	rows, err := dbq.New(tx).ListRequests(ctx, arg)
	out := make([]Request, len(rows))
	for i, row := range rows {
		out[i] = fromRow(row.SupportAccessRequest)
		out[i].OrgName, out[i].Status, out[i].ExpiresAt = row.OrgName, row.Shown, row.Ends
	}
	return out, err
}

// Active is an access that goes on, for the banner that every member sees.
type Active struct {
	RequestID uuid.UUID
	ExpiresAt time.Time
	User      string // the name of the person
	Emergency bool
	MSPName   string // Request.MSPName
}

// Active returns the accesses to orgID that go on, the next one to end first, in the
// caller's tx, also one of dbx.InOrg. The caller checks who may know.
func (s *Service) Active(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) ([]Active, error) {
	rows, err := dbq.New(tx).ActiveAccesses(ctx, orgID)
	out := make([]Active, len(rows))
	for i, r := range rows {
		out[i] = Active{RequestID: r.ID, ExpiresAt: r.ExpiresAt, User: r.RequesterName, Emergency: r.Emergency, MSPName: r.MspName}
	}
	return out, err
}
