package app

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// Whom the operations pick, by organization and account.
const (
	raceMembers  = "SELECT m.org_id, m.user_id FROM membership m JOIN users u ON u.id = m.user_id JOIN organization o ON o.id = m.org_id WHERE true"
	raceOwners   = raceMembers + " AND m.role = 'owner' AND m.disabled_at IS NULL"
	raceNoAdmins = raceMembers + " AND NOT u.instance_admin"
	raceAdmins   = "SELECT o.id, u.id FROM organization o CROSS JOIN users u WHERE u.instance_admin"
	raceOrder    = " ORDER BY o.purge_started_at IS NULL, 1, 2"
)

// orgOperation is one thing that a person, a provider or the server does.
type orgOperation struct {
	name string
	run  func(ctx context.Context, r *rand.Rand) error
}

// operations are what a worker chooses from.
func (x *orgRaces) operations() []orgOperation {
	ops := append(x.memberOperations(),
		orgOperation{"purge", x.purge},
		orgOperation{"delete", x.by(raceOwners+" AND o.state = 'active'", func(ctx context.Context, _ *rand.Rand, p principal.Principal) error {
			var name string
			if err := x.sys.QueryRow(ctx, "SELECT coalesce((SELECT name FROM organization WHERE id = $1), '')", p.OrgID).Scan(&name); err != nil {
				return err
			}
			_, err := x.life.Delete(ctx, p, name)
			return err
		})},
		orgOperation{"restore", x.by(raceOwners+" AND o.state = 'pending_deletion'", func(ctx context.Context, _ *rand.Rand, p principal.Principal) error {
			return x.life.Restore(ctx, p)
		})})
	if !x.admins {
		return ops
	}
	return append(append(ops, x.supportOperations()...),
		orgOperation{"suspend", x.by(raceAdmins+" AND o.state = 'active'", func(ctx context.Context, _ *rand.Rand, p principal.Principal) error {
			return x.life.Suspend(ctx, p, p.OrgID)
		})},
		orgOperation{"block", x.by(raceAdmins+" AND o.state IN ('active', 'suspended')", func(ctx context.Context, _ *rand.Rand, p principal.Principal) error {
			return x.life.Block(ctx, p, p.OrgID)
		})},
		orgOperation{"resume", x.by(raceAdmins+" AND o.state <> 'active'", func(ctx context.Context, _ *rand.Rand, p principal.Principal) error {
			return x.life.Resume(ctx, p, p.OrgID)
		})},
		orgOperation{"delete by an instance admin", x.by(raceAdmins+" AND o.state <> 'pending_deletion'", func(ctx context.Context, _ *rand.Rand, p principal.Principal) error {
			_, err := x.life.DeleteByAdmin(ctx, p, p.OrgID)
			return err
		})})
}

// purge runs the purge of every organization that is being deleted. Each is made due in a
// transaction of its own, which waits for no second one while it holds the first.
func (x *orgRaces) purge(ctx context.Context, _ *rand.Rand) error {
	rows, _ := x.sys.Query(ctx, "SELECT id FROM organization WHERE state = 'pending_deletion' AND purge_after > now()")
	orgs, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	for _, org := range orgs {
		err = errors.Join(err, dbx.System(ctx, x.pool, dbx.ReasonPurge, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "UPDATE organization SET purge_after = now() WHERE id = $1 AND state = 'pending_deletion'", org)
			return err
		}))
	}
	if err != nil {
		return err
	}
	_, err = x.purger.Run(ctx)
	return err
}

// memberOperations change who belongs to an organization, and the accounts.
func (x *orgRaces) memberOperations() []orgOperation {
	users := x.d.Identity
	return []orgOperation{
		{"change a role", x.by(raceOwners, func(ctx context.Context, r *rand.Rand, p principal.Principal) error {
			_, target, err := x.pick(ctx, r, raceMembers+" AND m.org_id = $1", p.OrgID)
			if err != nil {
				return err
			}
			return users.UpdateMemberRole(principal.With(ctx, p), target, orgRaceRoles[r.IntN(len(orgRaceRoles))])
		})},
		{"remove a member", x.by(raceOwners, func(ctx context.Context, r *rand.Rand, p principal.Principal) error {
			_, target, err := x.pick(ctx, r, raceNoAdmins+" AND m.org_id = $1", p.OrgID)
			if err != nil {
				return err
			}
			return users.RemoveMember(principal.With(ctx, p), target)
		})},
		{"disable", x.inTx(raceNoAdmins, func(ctx context.Context, tx pgx.Tx, org, user uuid.UUID) error {
			return users.Deprovision(ctx, tx, org, user, "scim", "scim:test")
		})},
		{"enable", x.inTx(raceMembers+" AND m.disabled_at IS NOT NULL", func(ctx context.Context, tx pgx.Tx, org, user uuid.UUID) error {
			return users.Reactivate(ctx, tx, org, user, "scim:test")
		})},
		{"provision", func(ctx context.Context, r *rand.Rand) error {
			org, _, err := x.pick(ctx, r, raceOwners)
			if err != nil {
				return err
			}
			return x.provision(ctx, org)
		}},
		{"delete an account", x.inTx(raceMembers, func(ctx context.Context, tx pgx.Tx, _, user uuid.UUID) error {
			var email string
			if err := tx.QueryRow(ctx, "SELECT coalesce((SELECT email FROM users WHERE id = $1), '')", user).Scan(&email); err != nil {
				return err
			}
			_, err := users.DeleteUser(ctx, tx, email)
			return err
		})},
		{"create an organization", x.create},
		{raceCreateChild, x.by(raceParents, x.createChild)},
		{raceDetach, x.by(raceMembers+" AND o.parent_id IS NOT NULL", func(ctx context.Context, _ *rand.Rand, p principal.Principal) error {
			_, err := x.life.Detach(ctx, p.OrgID)
			return err
		})},
	}
}

// create makes an organization with three members, unless there are enough.
func (x *orgRaces) create(ctx context.Context, r *rand.Rand) error {
	_, user, err := x.pick(ctx, r, raceMembers)
	if err != nil {
		return err
	}
	var org uuid.UUID
	err = dbx.System(ctx, x.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		var full bool
		if err := tx.QueryRow(ctx, "SELECT count(*) >= $1 FROM organization WHERE parent_id IS NULL", x.most).Scan(&full); err != nil {
			return err
		}
		if full {
			return apperr.ErrFailedPrecondition
		}
		org, err = x.d.Identity.CreateOrganization(ctx, tx, uuid.NewString(), user)
		return err
	})
	if connect.CodeOf(err) == connect.CodeUnavailable {
		return errors.Join(err, apperr.ErrUnavailable) // as inviteToChild: another one holds the accounts
	}
	for range 3 {
		if err == nil {
			err = x.provision(ctx, org)
		}
	}
	return err
}

// provision adds a new account to org, as an identity provider does.
func (x *orgRaces) provision(ctx context.Context, org uuid.UUID) error {
	return dbx.System(ctx, x.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
		_, _, err := x.d.Identity.Provision(ctx, tx, org, sdk.ProvisionInput{Email: uuid.NewString() + "@example.com", Name: "New"})
		return err
	})
}

// by runs fn as one of the people that query selects, an owner or an instance admin.
func (x *orgRaces) by(query string, fn func(context.Context, *rand.Rand, principal.Principal) error) func(context.Context, *rand.Rand) error {
	return func(ctx context.Context, r *rand.Rand) error {
		org, user, err := x.pick(ctx, r, query)
		if err != nil {
			return err
		}
		return fn(ctx, r, principal.Principal{OrgID: org, UserID: user, Role: principal.RoleOwner, InstanceAdmin: strings.HasPrefix(query, raceAdmins)})
	}
}

// inTx runs fn for one of the memberships that query selects, in a transaction of the
// system, as a module does. It is one of pool: sys has two connections, which must not
// wait for a lock.
func (x *orgRaces) inTx(query string, fn func(ctx context.Context, tx pgx.Tx, org, user uuid.UUID) error) func(context.Context, *rand.Rand) error {
	return func(ctx context.Context, r *rand.Rand) error {
		org, user, err := x.pick(ctx, r, query)
		if err != nil {
			return err
		}
		return dbx.System(ctx, x.pool, dbx.ReasonInstance, func(tx pgx.Tx) error { return fn(ctx, tx, org, user) })
	}
}

// pick chooses one row of query, an organization and an account. The first rows, of the
// organizations whose purge has begun, come more often: there the operations meet it.
func (x *orgRaces) pick(ctx context.Context, r *rand.Rand, query string, args ...any) (org, user uuid.UUID, err error) {
	rows, _ := x.sys.Query(ctx, query+raceOrder, args...)
	type pair struct{ Org, User uuid.UUID }
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[pair])
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if len(all) == 0 {
		return uuid.Nil, uuid.Nil, apperr.ErrNotFound
	}
	one := all[min(r.IntN(len(all)), r.IntN(len(all)))]
	return one.Org, one.User, nil
}
