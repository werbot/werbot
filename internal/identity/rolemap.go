package identity

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/principal"
)

// ApplyRoleMapping sets the role of userID in ref.OrgID from the role rules
// of ref.Mapping over groups in the caller's tx: the highest match, member
// when none matches, unchanged without role rules (team rules are ignored:
// a module sets teams itself). An owner is never changed and never granted.
// A change is audited member.role_update {from, to, idp_id} by the system. An
// organization that is not active refuses the role admin to who has it not yet (the
// errors of orgstate) and keeps tx usable; the way down to member passes.
func (s *Service) ApplyRoleMapping(ctx context.Context, tx pgx.Tx, ref IdPRef, userID uuid.UUID, groups []string) error {
	var rules []ClaimMapping
	for _, r := range ref.Mapping {
		if r.Role != "" {
			rules = append(rules, r)
		}
	}
	_, role := ApplyMapping(rules, map[string][]string{"groups": groups})
	if role != principal.RoleAdmin && role != principal.RoleMember {
		return nil
	}
	var from string
	set := func(tx pgx.Tx) (_ bool, err error) {
		from, err = newStore(tx).SetExternalRole(ctx, dbq.SetExternalRoleParams{Role: role, OrgID: ref.OrgID, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) { // an owner, the role already, or no member
			return false, nil
		}
		return err == nil, err
	}
	var changed bool
	var err error
	if role == principal.RoleAdmin {
		changed, err = whileActive(ctx, tx, ref.OrgID, set)
	} else {
		changed, err = set(tx)
	}
	if err != nil || !changed {
		return err
	}
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &ref.OrgID, ActorKind: "system", Action: "member.role_update",
		TargetType: "user", TargetID: userID.String(), Data: map[string]any{"from": from, "to": role, "idp_id": ref.IdPID}})
}
