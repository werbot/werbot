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
// connection: whoever ends an access finds one. Never call it in a transaction. What ends
// a support access does not need it.
func (s *Service) ChangingMembers(ctx context.Context, who uuid.UUID, fn func() error) error {
	return s.changes.Do(ctx, []uuid.UUID{who}, fn)
}

// changeMembers is dbx.InOrg for a transaction that changes a member (ChangingMembers).
func (s *Service) changeMembers(ctx context.Context, orgID, userID uuid.UUID, fn func(pgx.Tx) error) error {
	return s.ChangingMembers(ctx, orgID, func() error { return dbx.InOrg(ctx, s.pool, orgID, userID, fn) })
}

// lockTarget returns userID's role in p's organization; only an owner may
// change an owner. Owner rows are locked first, as ensureNotLastOwner does,
// so concurrent role changes take their locks in one order. Under that lock
// an owner principal must still be an owner: the session role may be stale.
// Nobody changes a temporary member (errSupportMember).
func lockTarget(ctx context.Context, st *dbq.Queries, p principal.Principal, userID uuid.UUID) (string, error) {
	owners, err := lockOwners(ctx, st, p.OrgID, userID)
	if err != nil {
		return "", err
	}
	if p.Role == principal.RoleOwner && !slices.Contains(owners, p.UserID) {
		return "", fmt.Errorf("no longer an owner: %w", apperr.ErrPermissionDenied)
	}
	r, err := st.LockMemberRole(ctx, dbq.LockMemberRoleParams{OrgID: p.OrgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("member not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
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
	return s.changeMembers(ctx, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		from, err := lockTarget(ctx, st, p, userID)
		if err != nil {
			return err
		}
		if role != principal.RoleOwner {
			if err := ensureNotLastOwner(ctx, st, p.OrgID, userID); err != nil {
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

// errNotRemoved: others hold the locks of the member (dbx.Again).
var errNotRemoved = fmt.Errorf("the member has not been removed, try again later: %w", apperr.ErrUnavailable)

// RemoveMember removes userID from the caller's organization; the user's
// sessions and team memberships there go with it, and the email change link
// asked for there is void. It tries again when the database is busy (dbx.Again).
func (s *Service) RemoveMember(ctx context.Context, userID uuid.UUID) error {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err != nil {
		return err
	}
	return dbx.Again(ctx, errNotRemoved, func(ctx context.Context, fn func(pgx.Tx) error) error {
		return s.changeMembers(ctx, p.OrgID, p.UserID, fn)
	}, func(ctx context.Context, tx pgx.Tx) error {
		st := newStore(tx)
		if _, err := lockTarget(ctx, st, p, userID); err != nil {
			return err
		}
		if err := ensureNotLastOwner(ctx, st, p.OrgID, userID); err != nil {
			return err
		}
		if err := st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: userID, Kind: tokenEmailChange, OrgID: &p.OrgID}); err != nil {
			return err
		}
		if err := st.LockMemberAgents(ctx, dbq.LockMemberAgentsParams{OrgID: p.OrgID, UserID: userID}); err != nil {
			return err
		}
		if err := st.DeleteMembership(ctx, dbq.DeleteMembershipParams{OrgID: p.OrgID, UserID: userID}); err != nil {
			return err
		}
		return writeMemberAudit(ctx, tx, "member.remove", p.OrgID, p.UserID, userID, nil)
	})
}
