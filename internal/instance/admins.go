package instance

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/instance/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

var (
	// errNoBrowser refuses the token of a CLI or of another program.
	errNoBrowser = fmt.Errorf("this needs a browser session: %w", apperr.ErrPermissionDenied)
	// errNotTaken: others hold the locks of the installation, the account or its support access.
	errNotTaken = fmt.Errorf("the right has not been taken away, try again later: %w", apperr.ErrUnavailable)
)

// browserAdmin is admin in a browser session.
func browserAdmin(ctx context.Context) (principal.Principal, error) {
	p, err := admin(ctx)
	if err == nil && p.AuthMethod != principal.AuthMethodCookie {
		err = errNoBrowser
	}
	return p, err
}

// ListAdmins returns a page of the instance admins, the oldest account first, and the
// next page number, as ListOrganizations.
func (s *Service) ListAdmins(ctx context.Context, page, pageSize int) ([]Admin, int, error) {
	if _, err := browserAdmin(ctx); err != nil {
		return nil, 0, err
	}
	return paged(page, pageSize, func(limit, offset int32) (out []Admin, err error) {
		err = s.system(ctx, func(tx pgx.Tx, q *dbq.Queries) error {
			rows, err := q.ListInstanceAdmins(ctx, dbq.ListInstanceAdminsParams{RowOffset: offset, RowLimit: limit})
			if err != nil {
				return err
			}
			managers, err := orgstate.Managers(ctx, tx, uuid.Nil)
			for _, r := range rows {
				out = append(out, Admin{ID: r.ID, Name: r.Name, Login: r.Login, Email: r.Email, CanManage: managers[r.ID]})
			}
			return err
		})
		return out, err
	})
}

// RemoveAdmin takes the right of an instance admin from the user userID, who can be the
// caller (instance.admin.remove). What the right opened ends with it: each request reads
// it anew, the support access of that person ends at the commit and the requests that
// wait now. The memberships and sessions stay. Somebody without the right and an unknown
// id are apperr.ErrNotFound; the last one who can manage the installation is
// apperr.ErrFailedPrecondition. While others hold the account it tries again a few times
// and leaves the installation free meanwhile; after that nothing has changed (errNotTaken).
func (s *Service) RemoveAdmin(ctx context.Context, userID string) error {
	p, err := browserAdmin(ctx)
	if err != nil {
		return err
	}
	id, err := rpcid.One(userID)
	if err != nil {
		return err
	}
	begin := func(ctx context.Context, fn func(pgx.Tx) error) error {
		return dbx.System(ctx, s.pool, dbx.ReasonInstance, fn)
	}
	return dbx.Again(ctx, errNotTaken, begin, func(ctx context.Context, tx pgx.Tx) error {
		email, err := s.orgs.RemoveInstanceAdmin(ctx, tx, p.UserID, id)
		if err != nil {
			return err
		}
		if err := s.support.AdminRemoved(ctx, tx, id); err != nil {
			return err
		}
		return audit(ctx, tx, p, auditlog.Event{Action: "instance.admin.remove", TargetType: "user", TargetID: id.String(),
			Data: map[string]any{"email": email}})
	})
}
