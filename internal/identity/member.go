package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Member is a user's membership in the caller's organization; DisabledAt
// and DisabledReason are set for a disabled membership only, ExpiresAt and
// SupportRequestID for the temporary one of support access.
type Member struct {
	User             User
	Role             string
	JoinedAt         time.Time
	DisabledAt       *time.Time
	DisabledReason   string
	ExpiresAt        *time.Time
	SupportRequestID *uuid.UUID
}

var roles = []string{principal.RoleOwner, principal.RoleAdmin, principal.RoleMember}

// checkRole rejects an unknown role and lets only an owner grant "owner".
func checkRole(p principal.Principal, role string) error {
	if !slices.Contains(roles, role) {
		return fmt.Errorf("unknown role %q: %w", role, apperr.ErrInvalidArgument)
	}
	if role == principal.RoleOwner && p.Role != principal.RoleOwner {
		return fmt.Errorf("only an owner grants owner: %w", apperr.ErrPermissionDenied)
	}
	return nil
}

// ChangingMembers runs fn, whose transaction changes a member or an account of who, an
// organization or a person. Such a change waits for the locks of others with a connection
// of the pool, so only a few run at once and the next ones wait here, before fn takes a
// connection: whoever ends an access finds one. A transaction that fn opens with the ctx
// that it gets gives up a wait for a lock after changeLockWait, so that the place is soon
// free for others. Never call it in a transaction. What ends a support access does not need it.
func (s *Service) ChangingMembers(ctx context.Context, who uuid.UUID, fn func(ctx context.Context) error) error {
	return s.changes.Do(ctx, []uuid.UUID{who}, func() error { return dbx.WithLockWait(ctx, changeLockWait, fn) })
}

// ChangingGroups is ChangingMembers for a transaction that changes a group of the directory of
// orgID with the teams and roles of its people: it has places of its own (dbx.GroupPlaces).
func (s *Service) ChangingGroups(ctx context.Context, orgID uuid.UUID, fn func(ctx context.Context) error) error {
	return s.groups.Do(ctx, []uuid.UUID{orgID}, func() error { return dbx.WithLockWait(ctx, changeLockWait, fn) })
}

// changeMembers is dbx.InOrg for a transaction that changes a member (ChangingMembers).
func (s *Service) changeMembers(ctx context.Context, orgID, userID uuid.UUID, fn func(pgx.Tx) error) error {
	return s.ChangingMembers(ctx, orgID, func(ctx context.Context) error { return dbx.InOrg(ctx, s.pool, orgID, userID, fn) })
}

// lockTarget returns userID's role in p's organization; only an owner may
// change an owner. Owner rows are locked first, as ensureNotLastOwner does,
// so concurrent role changes take their locks in one order. After the last
// wait p must still have its right (stillManages).
// Nobody changes a temporary member (errSupportMember).
func lockTarget(ctx context.Context, st *dbq.Queries, p principal.Principal, userID uuid.UUID) (string, error) {
	owners, err := lockOwners(ctx, st, p.OrgID, userID)
	if err != nil {
		return "", err
	}
	r, err := st.LockMemberRole(ctx, dbq.LockMemberRoleParams{OrgID: p.OrgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("member not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	if err := stillManages(ctx, st, p, owners); err != nil {
		return "", err
	}
	if r.Support {
		return "", errSupportMember
	}
	role := r.Role
	if role == principal.RoleOwner && p.Role != principal.RoleOwner {
		return "", fmt.Errorf("only an owner changes an owner: %w", apperr.ErrPermissionDenied)
	}
	return role, nil
}

// stillManages refuses p, whose role is that of the sign-in, when it is no enabled owner or
// admin any more. owners are locked, as by everybody who removes or disables an admin or changes
// the role on the Members page (lockOwners). A role mapping only has the queue and the row of the
// admin: only after the last wait of the caller is it seen here in any case.
func stillManages(ctx context.Context, st *dbq.Queries, p principal.Principal, owners []uuid.UUID) error {
	if p.Role == principal.RoleOwner {
		if !slices.Contains(owners, p.UserID) {
			return fmt.Errorf("no longer an owner: %w", apperr.ErrPermissionDenied)
		}
		return nil
	}
	m, err := st.GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: p.OrgID, UserID: p.UserID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (m.Disabled || m.Role == principal.RoleMember) {
		return fmt.Errorf("no longer an admin: %w", apperr.ErrPermissionDenied)
	}
	return err
}

// writeMemberAudit records action on the user target; uuid.Nil means no target.
func writeMemberAudit(ctx context.Context, tx pgx.Tx, action string, orgID, actorID, target uuid.UUID, data map[string]any) error {
	e := auditlog.Event{OrgID: &orgID, ActorUserID: &actorID, ActorKind: "user", Action: action, IP: clientip.From(ctx), Data: data}
	if target != uuid.Nil {
		e.TargetType, e.TargetID = "user", target.String()
	}
	return auditlog.Write(ctx, tx, e)
}

// ListMembers returns the members and pending invites of the caller's organization.
func (s *Service) ListMembers(ctx context.Context) ([]Member, []Invite, error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err != nil {
		return nil, nil, err
	}
	var (
		members []Member
		invites []Invite
	)
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		rows, err := st.ListMembers(ctx, p.OrgID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			members = append(members, Member{
				User: User{ID: r.ID, Email: r.Email, Login: r.Login, Name: r.Name, CreatedAt: r.CreatedAt},
				Role: r.Role, JoinedAt: r.JoinedAt, DisabledAt: r.DisabledAt, DisabledReason: r.DisabledReason,
				ExpiresAt: r.ExpiresAt, SupportRequestID: r.SupportRequestID,
			})
		}
		inv, err := st.ListInvites(ctx, p.OrgID)
		if err != nil {
			return err
		}
		for _, r := range inv {
			invites = append(invites, Invite(r))
		}
		return nil
	})
	return members, invites, err
}

// UpdateMemberRole sets the role of userID in the caller's organization. While
// sso_enforced is on, a former owner's cookie sessions there end.
func (s *Service) UpdateMemberRole(ctx context.Context, userID uuid.UUID, role string) error {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err != nil {
		return err
	}
	if err := checkRole(p, role); err != nil {
		return err
	}
	if err := s.learnPlans(ctx, p.OrgID, userID); err != nil {
		return err
	}
	return s.changeMembers(ctx, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		from, err := lockTarget(ctx, st, p, userID)
		if err != nil {
			return err
		}
		if from == principal.RoleOwner && role != principal.RoleOwner {
			if err := s.ensureOwnerMayGo(ctx, tx, p.OrgID, userID); err != nil {
				return err
			}
		}
		if err := st.UpdateMemberRole(ctx, dbq.UpdateMemberRoleParams{OrgID: p.OrgID, UserID: userID, Role: role}); err != nil {
			return err
		}
		if err := endFormerOwnerSessions(ctx, st, p.OrgID, userID, from, role); err != nil {
			return err
		}
		return writeMemberAudit(ctx, tx, "member.role_update", p.OrgID, p.UserID, userID, map[string]any{"from": from, "to": role})
	})
}
