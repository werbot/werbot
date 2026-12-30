package app

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess"
)

// raceSupport is the support access of d, which has a mail server here, so that an
// emergency access is possible.
func raceSupport(d *services) *supportaccess.Service {
	return supportaccess.New(supportaccess.Config{Pool: d.pool, Identity: d.Identity, Sessions: d.Sessions, Emails: emailQueue{d, d.Box}, MailDelivery: true})
}

// Whom the operations of support pick: an instance admin and an organization of others,
// and an open request with an owner who can decide about it.
const (
	raceStrangers = raceAdmins + " AND NOT EXISTS (SELECT 1 FROM membership m WHERE m.org_id = o.id AND m.user_id = u.id)"
	raceDeciders  = raceOwners + " AND EXISTS (SELECT 1 FROM support_access_request r WHERE r.org_id = m.org_id AND r.status IN ('pending', 'active'))"
	raceRequest   = "SELECT id, requested_by, status FROM support_access_request WHERE org_id = $1 AND status IN ('pending', 'active') ORDER BY random() LIMIT 1"
)

// supportOperations ask for support access, decide about it and end it.
func (x *orgRaces) supportOperations() []orgOperation {
	return []orgOperation{
		{"ask for support access", x.inTx(raceStrangers, func(ctx context.Context, tx pgx.Tx, org, user uuid.UUID) error {
			_, err := x.support.Create(ctx, tx, supportaccess.NewRequest{OrgID: org, RequestedBy: user, Reason: "A session does not start",
				Role: principal.RoleAdmin, Duration: time.Hour, Emergency: rand.IntN(2) == 0}) //nolint:gosec // not a secret
			return err
		})},
		{"decide about support access", x.by(raceDeciders, func(ctx context.Context, r *rand.Rand, p principal.Principal) error {
			id, _, status, err := x.openRequest(ctx, p.OrgID)
			if err != nil {
				return err
			}
			decide := x.support.Approve
			if status == "active" {
				decide = x.support.Revoke
			} else if r.IntN(3) == 0 {
				decide = x.support.Deny
			}
			_, err = decide(ctx, p, id)
			return err
		})},
		{"end the own support access", x.by(raceDeciders, func(ctx context.Context, _ *rand.Rand, p principal.Principal) error {
			id, user, _, err := x.openRequest(ctx, p.OrgID)
			if err != nil {
				return err
			}
			_, err = x.support.End(ctx, principal.Principal{UserID: user}, id)
			return err
		})},
		{"support.expire", x.expire},
	}
}

func (x *orgRaces) openRequest(ctx context.Context, org uuid.UUID) (id, user uuid.UUID, status string, err error) {
	err = x.sys.QueryRow(ctx, raceRequest, org).Scan(&id, &user, &status)
	if errors.Is(err, pgx.ErrNoRows) { // somebody has closed it since
		err = apperr.ErrNotFound
	}
	return id, user, status, err
}

// expire lets the time of one request be over and runs the job. A lock that it does not
// get in a second is left to the next run.
func (x *orgRaces) expire(ctx context.Context, _ *rand.Rand) error {
	if err := dbx.System(ctx, x.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE support_access_request SET expires_at = now() WHERE id = (
			SELECT id FROM support_access_request WHERE status = 'pending' AND expires_at > now() ORDER BY random() LIMIT 1 FOR UPDATE SKIP LOCKED)`)
		return err
	}); err != nil {
		return err
	}
	err := x.support.Expire(ctx)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return nil
	}
	return err
}
