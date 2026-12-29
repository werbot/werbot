package identity

import (
	"context"
	"maps"
	"slices"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/principal"
)

// QueueRoles queues tx for the change of the roles that ref.Mapping gives, before the first
// change of groups or teams (queue.go): groups has everybody the change is about with each
// group they are in before or after it. It returns by id those whose role may change, who are
// admins now or become one; for anybody else the role has not to be worked out. The groups
// are read again after it, in new statements. The whole wait is bounded by changeLockWait.
func (s *Service) QueueRoles(ctx context.Context, tx pgx.Tx, ref IdPRef, groups map[uuid.UUID][]string) ([]uuid.UUID, error) {
	var admins []uuid.UUID
	for u, names := range groups {
		if _, role := ApplyMapping(ref.Mapping, map[string][]string{"groups": names}); role == principal.RoleAdmin {
			admins = append(admins, u)
		}
	}
	st := newStore(tx)
	// lock_timeout counts for each queue anew, and this waits for one after the other.
	limit, err := st.SwapStatementLimit(ctx, strconv.FormatInt(changeLockWait.Milliseconds(), 10))
	if err != nil {
		return nil, err
	}
	users, err := st.QueueForRoles(ctx, dbq.QueueForRolesParams{OrgID: ref.OrgID, Users: slices.Collect(maps.Keys(groups)), Admins: admins})
	if err != nil {
		return nil, err
	}
	_, err = st.SwapStatementLimit(ctx, limit.Was)
	return users, err
}

// ApplyRoleMapping sets the role of userID in ref.OrgID from the role rules
// of ref.Mapping over groups in the caller's tx: the highest match, member
// when none matches, unchanged without role rules (team rules are ignored:
// a module sets teams itself). An owner is never changed and never granted.
// A change is audited member.role_update {from, to, idp_id} by the system. An
// organization that is not active refuses the role admin to who has it not yet (the
// errors of orgstate) and keeps tx usable; the way down to member passes.
func (s *Service) ApplyRoleMapping(ctx context.Context, tx pgx.Tx, ref IdPRef, userID uuid.UUID, groups []string) error {
	return s.ApplyRoleMappings(ctx, tx, ref, map[uuid.UUID][]string{userID: groups})
}

// ApplyRoleMappings is ApplyRoleMapping for each user of groups, in a few round trips however
// many they are, with an event for each one whose role changes. When the organization is not
// active and refuses the role admin, nobody gets it; who loses it has lost it, and tx stays usable.
func (s *Service) ApplyRoleMappings(ctx context.Context, tx pgx.Tx, ref IdPRef, groups map[uuid.UUID][]string) error {
	if !slices.ContainsFunc(ref.Mapping, func(r ClaimMapping) bool { return r.Role != "" && r.TeamID == nil }) {
		return nil
	}
	users := map[string][]uuid.UUID{}
	for u, names := range groups {
		_, role := ApplyMapping(ref.Mapping, map[string][]string{"groups": names})
		users[role] = append(users[role], u)
	}
	if _, err := setRoles(ctx, tx, ref, principal.RoleMember, users[principal.RoleMember]); err != nil {
		return err
	}
	if len(users[principal.RoleAdmin]) == 0 {
		return nil
	}
	_, err := whileActive(ctx, tx, ref.OrgID, func(tx pgx.Tx) (bool, error) {
		return setRoles(ctx, tx, ref, principal.RoleAdmin, users[principal.RoleAdmin])
	})
	return err
}

// setRole is for one of LockExternalRoles.
const setRole = "UPDATE membership SET role = $3 WHERE org_id = $1 AND user_id = $2 AND support_request_id IS NULL"

// setRoles gives users the role of the mapping of ref and writes an event for each one who
// had another one. Each has a statement of their own, by user_id and in one round trip: one
// statement for all does not promise an order. Whoever is no admin any more loses the support
// access at the COMMIT in the order of the changes (support_access_over), and everybody ends
// accesses of several people by user_id.
func setRoles(ctx context.Context, tx pgx.Tx, ref IdPRef, role string, users []uuid.UUID) (changed bool, err error) {
	if len(users) == 0 {
		return false, nil
	}
	old, err := newStore(tx).LockExternalRoles(ctx, dbq.LockExternalRolesParams{OrgID: ref.OrgID, Users: users, Role: role})
	if err != nil {
		return false, err
	}
	if len(old) == 0 {
		return false, nil
	}
	b := &pgx.Batch{}
	for _, m := range old {
		b.Queue(setRole, ref.OrgID, m.UserID, role)
	}
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return false, err
	}
	from := map[string][]uuid.UUID{}
	for _, m := range old {
		from[m.Role] = append(from[m.Role], m.UserID)
	}
	for was, users := range from {
		if err := auditlog.WriteUsers(ctx, tx, roleEvent(ref, was, role), users); err != nil {
			return false, err
		}
	}
	return true, nil
}

// roleEvent is the event of a role that the mapping of ref has changed, without the user.
func roleEvent(ref IdPRef, from, to string) auditlog.Event {
	return auditlog.Event{OrgID: &ref.OrgID, ActorKind: "system", Action: "member.role_update",
		TargetType: "user", Data: map[string]any{"from": from, "to": to, "idp_id": ref.IdPID}}
}
