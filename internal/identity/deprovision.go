package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// The reasons a membership is disabled and its sessions revoked for: the
// sdk's, which modules pass.
const (
	ReasonSCIM = sdk.ReasonSCIM
	ReasonSSF  = sdk.ReasonSSF
	ReasonIdP  = sdk.ReasonIdP //nolint:revive // name fixed by contract
	// ReasonInactive: no activity for 90 days (compliance reports).
	ReasonInactive = sdk.ReasonInactive
)

// deprovisionReasons are the reasons Deprovision and RevokeSessions accept.
var deprovisionReasons = []string{ReasonSCIM, ReasonSSF, ReasonIdP, ReasonInactive}

// maxSourceLen bounds the source of a deprovisioning or reactivation.
const maxSourceLen = 128

// ErrLastOwner refuses to disable the last enabled owner of an organization.
var ErrLastOwner = fmt.Errorf("last owner cannot be disabled: %w", apperr.ErrFailedPrecondition)

// errNoMember: the user is not a member of the organization. Only lockMember
// returns it, so a caller can tell it from a dependency's ErrNotFound.
var errNoMember = fmt.Errorf("member not found: %w", apperr.ErrNotFound)

// errDepsNotSet: internal/app has not wired DeprovisionDeps.
var errDepsNotSet = errors.New("identity: deprovision dependencies not set")

// DeprovisionDeps are the steps of other services a deprovisioning runs in
// its transaction: grants and approvals, the user's agent runs and the live
// sessions of the gateways.
type DeprovisionDeps struct {
	RevokeAccess      func(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) error
	EndAgentRuns      func(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) error
	TerminateSessions func(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) error
	// EndSessionRuns ends the agent runs opened by the CLI sessions ids that
	// the caller revoked in tx for revokeReason (agentic.EndSessionRuns).
	// Every revoke of a CLI session calls it, not only a deprovisioning;
	// nil (unit tests) ends none.
	EndSessionRuns func(ctx context.Context, tx pgx.Tx, ids []uuid.UUID, revokeReason string) error
	// EndSupportAccess ends the support access of userID in every organization
	// before the account is deleted (deleteAccount), and closes the requests
	// that wait. tx runs as werbot_system and holds the user and the
	// memberships of the user. nil (unit tests) ends none: the database then
	// refuses to delete the account of an open request.
	EndSupportAccess func(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error
}

func (d DeprovisionDeps) set() bool {
	return d.RevokeAccess != nil && d.EndAgentRuns != nil && d.TerminateSessions != nil
}

// SetDeprovisionDeps wires the steps of the services created after s.
func (s *Service) SetDeprovisionDeps(d DeprovisionDeps) { s.deprov = d }

// endSessionRuns ends the agent runs of the CLI sessions ids revoked in tx
// for revokeReason (DeprovisionDeps.EndSessionRuns).
func (s *Service) endSessionRuns(ctx context.Context, tx pgx.Tx, ids []uuid.UUID, revokeReason string) error {
	if s.deprov.EndSessionRuns == nil {
		return nil
	}
	return s.deprov.EndSessionRuns(ctx, tx, ids, revokeReason)
}

// lockedMember is a membership under lock; lastOwner: it is the only
// enabled owner, by the role read under that lock; support: a temporary member.
type lockedMember struct{ disabled, support, lastOwner bool }

// lockMember locks the enabled owners of orgID, then userID's membership:
// the order of lockTarget, so concurrent owner changes cannot deadlock. Whoever writes
// after it goes on with dbx.EndingSupport.
func lockMember(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID) (lockedMember, error) {
	owners, err := st.LockOrgOwners(ctx, orgID)
	if err != nil {
		return lockedMember{}, err
	}
	temporary, err := st.QueueForSupportEnd(ctx, dbq.QueueForSupportEndParams{OrgID: orgID, UserID: userID})
	if err != nil {
		return lockedMember{}, err
	}
	var r dbq.LockMemberRoleRow
	if temporary > 0 {
		var t dbq.LockTemporaryRoleRow
		t, err = st.LockTemporaryRole(ctx, dbq.LockTemporaryRoleParams{OrgID: orgID, UserID: userID})
		r = dbq.LockMemberRoleRow(t)
	} else {
		r, err = st.LockMemberRole(ctx, dbq.LockMemberRoleParams{OrgID: orgID, UserID: userID})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedMember{}, errNoMember
	}
	others := slices.ContainsFunc(owners, func(id uuid.UUID) bool { return id != userID })
	return lockedMember{disabled: r.Disabled, support: r.Support, lastOwner: r.Role == principal.RoleOwner && !r.Disabled && !others}, err
}

func checkSource(source string) error {
	if source == "" || len(source) > maxSourceLen {
		return fmt.Errorf("source must be 1-%d bytes: %w", maxSourceLen, apperr.ErrInvalidArgument)
	}
	return nil
}

// checkReason validates reason and the wiring of Deprovision and RevokeSessions.
func (s *Service) checkReason(reason string) error {
	if !slices.Contains(deprovisionReasons, reason) {
		return fmt.Errorf("unknown reason %q: %w", reason, apperr.ErrInvalidArgument)
	}
	if !s.deprov.set() {
		return errDepsNotSet
	}
	return nil
}

// Deprovision disables userID's membership in orgID for reason (source names
// the caller, such as "scim:<id>") in the caller's tx: it ends the user's
// sessions there (cookie, CLI, agent profiles, MCP clients), revokes grants
// and approvals, ends the user's agent runs and the live gateway sessions,
// and audits member.deprovision by the system. A disabled member is left as
// is. The last enabled owner is refused with ErrLastOwner before any write,
// so tx stays usable.
func (s *Service) Deprovision(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason, source string) error {
	if err := checkSource(source); err != nil {
		return err
	}
	if err := s.checkReason(reason); err != nil {
		return err
	}
	tx, err := dbx.EndingSupport(ctx, tx, orgID, userID)
	if err != nil {
		return err
	}
	m, err := lockMember(ctx, newStore(tx), orgID, userID)
	if err != nil || m.disabled {
		return err
	}
	if m.lastOwner {
		return ErrLastOwner
	}
	if m.support {
		err = s.disableSupport(ctx, tx, orgID, userID, reason)
	} else {
		err = s.disable(ctx, tx, orgID, userID, reason)
	}
	if err != nil {
		return err
	}
	return systemMemberAudit(ctx, tx, "member.deprovision", orgID, userID, map[string]any{"reason": reason, "source": source})
}

// disable runs the writes of Deprovision. The sponsor's runs end as
// sponsor_disabled (EndAgentRuns) before the revoked CLI sessions end theirs,
// so only a run of another sponsor's agent ends as cli_session_revoked; the
// sessions are revoked first, keeping the cli_session-then-agent_run lock
// order of every revoke.
func (s *Service) disable(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) error {
	st := newStore(tx)
	if err := st.DisableMembership(ctx, dbq.DisableMembershipParams{Reason: reason, OrgID: orgID, UserID: userID}); err != nil {
		return err
	}
	_, cli, err := revokeSessions(ctx, st, orgID, userID, "deprovision")
	if err != nil {
		return err
	}
	if err := s.deprov.RevokeAccess(ctx, tx, orgID, userID); err != nil {
		return err
	}
	if err := s.deprov.EndAgentRuns(ctx, tx, orgID, userID); err != nil {
		return err
	}
	if err := s.endSessionRuns(ctx, tx, cli, "deprovision"); err != nil {
		return err
	}
	return s.deprov.TerminateSessions(ctx, tx, orgID, userID, "deprovision")
}

// RevokeSessions ends userID's sessions in orgID for reason in the caller's
// tx, as Deprovision does, but keeps the membership, grants and agent runs
// (but those of the revoked MCP client sessions, as every revoke ends);
// it audits member.sessions.revoke by the system. The support access of the
// user to other organizations ends too (signOutTx).
func (s *Service) RevokeSessions(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) error {
	if err := s.checkReason(reason); err != nil {
		return err
	}
	tx, err := dbx.EndingSupport(ctx, tx, orgID, userID)
	if err != nil {
		return err
	}
	if _, err := lockMember(ctx, newStore(tx), orgID, userID); err != nil {
		return err
	}
	if _, err := s.signOutTx(ctx, tx, orgID, userID, reason); err != nil {
		return err
	}
	if err := s.deprov.TerminateSessions(ctx, tx, orgID, userID, reason); err != nil {
		return err
	}
	return systemMemberAudit(ctx, tx, "member.sessions.revoke", orgID, userID, map[string]any{"reason": reason})
}

// Reactivate enables userID's disabled membership in orgID in the caller's
// tx and audits member.reactivate by the system. Role and teams stay as
// they were; no session is restored. An enabled member is left as is. An
// organization that is not active refuses (orgstate.RequireActive), and one
// without a place left in the plan with a limits.LimitError; as to the plan, see
// Provision. A temporary member is errSupportMember.
func (s *Service) Reactivate(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, source string) error {
	if err := checkSource(source); err != nil {
		return err
	}
	lock := func(st *dbq.Queries) error {
		m, err := lockMember(ctx, st, orgID, userID)
		if err == nil && m.support {
			err = errSupportMember
		}
		return err
	}
	return enableMember(ctx, tx, s.cfg.PlanLimits.For(ctx, orgID), orgID, userID, lock, func() error {
		return systemMemberAudit(ctx, tx, "member.reactivate", orgID, userID, map[string]any{"source": source})
	})
}

// ReactivateMember is Reactivate by p, an owner or admin of the organization;
// only an owner reactivates an owner.
func (s *Service) ReactivateMember(ctx context.Context, p principal.Principal, userID uuid.UUID) error {
	if !p.Manager() {
		return fmt.Errorf("owner or admin only: %w", apperr.ErrPermissionDenied)
	}
	org := s.cfg.PlanLimits.For(ctx, p.OrgID)
	return dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		lock := func(st *dbq.Queries) error {
			_, err := lockTarget(ctx, st, p, userID)
			return err
		}
		return enableMember(ctx, tx, org, p.OrgID, userID, lock, func() error {
			return writeMemberAudit(ctx, tx, "member.reactivate", p.OrgID, p.UserID, userID, map[string]any{"source": "ui"})
		})
	})
}

// enableMember enables userID's disabled membership in orgID, which lock
// locks, and then runs audit; an enabled member is left as is and not audited.
// The place in the plan and the state of the organization are checked first
// because of the lock order (limit, organization, owners, member), but a refusal
// counts only once lock let the caller in and the member is disabled, that of the
// state before that of the plan. A savepoint undoes a refused look at the state:
// the organization is not locked while lock waits, and tx stays usable.
func enableMember(ctx context.Context, tx pgx.Tx, org limits.Org, orgID, userID uuid.UUID, lock func(*dbq.Queries) error, audit func() error) error {
	full := org.CheckSubject(ctx, tx, sdk.LimitActiveHumans, userID)
	if full != nil && !errors.Is(full, sdk.ErrLimitReached) {
		return full
	}
	inactive := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { //nolint:forbidigo // savepoint on the caller's tx, not a pool
		return orgstate.RequireActive(ctx, sp, orgID)
	})
	st := newStore(tx)
	if err := lock(st); err != nil {
		return err
	}
	m, err := st.GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: orgID, UserID: userID})
	if err != nil || !m.Disabled {
		return err
	}
	if inactive != nil {
		return inactive
	}
	if full != nil {
		return full
	}
	if _, err := st.EnableMembership(ctx, dbq.EnableMembershipParams{OrgID: orgID, UserID: userID}); err != nil {
		return err
	}
	return audit()
}

// systemMemberAudit records action by the system on the user target.
func systemMemberAudit(ctx context.Context, tx pgx.Tx, action string, orgID, userID uuid.UUID, data map[string]any) error {
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "system", Action: action,
		TargetType: "user", TargetID: userID.String(), Data: data})
}
