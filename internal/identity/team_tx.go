package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
)

// The team functions below run in the caller's transaction, without a
// principal and without audit: TeamService adds both, modules (through the
// sdk) audit themselves. A duplicate name ends the transaction (the caller
// rolls back); the other refusals run no failing statement.

// CreateTeamTx creates an empty team name in orgID.
func (s *Service) CreateTeamTx(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, name string) (uuid.UUID, error) {
	r, _, err := createTeam(ctx, newStore(tx), orgID, name)
	return r.ID, err
}

// RenameTeamTx renames the team teamID of orgID.
func (s *Service) RenameTeamTx(ctx context.Context, tx pgx.Tx, orgID, teamID uuid.UUID, name string) error {
	_, err := renameTeam(ctx, newStore(tx), orgID, teamID, name)
	return err
}

// DeleteTeamTx deletes the team teamID of orgID with its memberships.
func (s *Service) DeleteTeamTx(ctx context.Context, tx pgx.Tx, orgID, teamID uuid.UUID) error {
	_, err := deleteTeam(ctx, newStore(tx), orgID, teamID)
	return err
}

// SetTeamMemberTx adds userID to the team teamID of orgID (member) or
// removes it; nothing to change is nil. An organization that is not active
// refuses a new member of a team (the errors of orgstate) and keeps tx usable.
func (s *Service) SetTeamMemberTx(ctx context.Context, tx pgx.Tx, orgID, teamID, userID uuid.UUID, member bool) error {
	_, err := setTeamMember(ctx, tx, orgID, teamID, userID, member)
	return err
}

// SetTeamMembersTx is SetTeamMemberTx for each of userIDs in a few statements, however many
// they are. To add somebody who is no member of orgID is ErrNotFound and nobody joins; to
// remove such a user is nothing to change.
func (s *Service) SetTeamMembersTx(ctx context.Context, tx pgx.Tx, orgID, teamID uuid.UUID, userIDs []uuid.UUID, member bool) error {
	st := newStore(tx)
	if ok, err := st.TeamExists(ctx, dbq.TeamExistsParams{TeamID: teamID, OrgID: orgID}); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("team not found: %w", apperr.ErrNotFound)
	}
	if !member {
		return st.RemoveTeamMembers(ctx, dbq.RemoveTeamMembersParams{TeamID: teamID, OrgID: orgID, Users: userIDs})
	}
	unknown, err := st.NotMembers(ctx, dbq.NotMembersParams{OrgID: orgID, Users: userIDs})
	if err != nil {
		return err
	}
	if len(unknown) > 0 {
		return fmt.Errorf("member %s not found: %w", unknown[0], apperr.ErrNotFound)
	}
	_, err = whileActive(ctx, tx, orgID, func(tx pgx.Tx) (bool, error) {
		n, err := newStore(tx).JoinTeamAll(ctx, dbq.JoinTeamAllParams{TeamID: teamID, OrgID: orgID, Users: userIDs})
		return n > 0, err
	})
	if isForeignKeyViolation(err) { // gone since the look above
		return fmt.Errorf("team or member not found: %w", apperr.ErrNotFound)
	}
	return err
}

// RemoveTeamMemberTx removes userID from the team teamID of orgID in tx,
// audited team.member_remove {team_id, user_id, reason} by actor (nil: the
// system),
// unlike the functions above. A team outside orgID or a user not in the
// team is ErrNotFound and leaves tx usable.
func (s *Service) RemoveTeamMemberTx(ctx context.Context, tx pgx.Tx, orgID, teamID, userID uuid.UUID, actor *uuid.UUID, reason string) error {
	changed, err := setTeamMember(ctx, tx, orgID, teamID, userID, false)
	if errors.Is(err, apperr.ErrNotFound) || err == nil && !changed {
		return fmt.Errorf("team member not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return err
	}
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &orgID, ActorUserID: actor, ActorKind: auditlog.ActorKind(actor), Action: "team.member_remove",
		TargetType: "team", TargetID: teamID.String(), IP: clientip.From(ctx), Data: map[string]any{"team_id": teamID, "user_id": userID, "reason": reason}})
}

// createTeam creates the team name, trimmed and checked, in orgID.
func createTeam(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, name string) (dbq.CreateTeamRow, string, error) {
	name, err := teamName(name)
	if err != nil {
		return dbq.CreateTeamRow{}, "", err
	}
	r, err := st.CreateTeam(ctx, dbq.CreateTeamParams{OrgID: orgID, Name: name})
	return r, name, teamErr(err)
}

func renameTeam(ctx context.Context, st *dbq.Queries, orgID, teamID uuid.UUID, name string) (dbq.RenameTeamRow, error) {
	name, err := teamName(name)
	if err != nil {
		return dbq.RenameTeamRow{}, err
	}
	r, err := st.RenameTeam(ctx, dbq.RenameTeamParams{ID: teamID, OrgID: orgID, Name: name})
	return r, teamErr(err)
}

// deleteTeam deletes the team and returns its name.
func deleteTeam(ctx context.Context, st *dbq.Queries, orgID, teamID uuid.UUID) (string, error) {
	name, err := st.DeleteTeam(ctx, dbq.DeleteTeamParams{ID: teamID, OrgID: orgID})
	return name, teamErr(err)
}

// setTeamMember adds or removes userID; changed reports whether a row did.
// The team and the member must exist in orgID, checked before any write; nobody
// joins a team of an organization that is not active (whileActive).
func setTeamMember(ctx context.Context, tx pgx.Tx, orgID, teamID, userID uuid.UUID, member bool) (changed bool, err error) {
	st := newStore(tx)
	ok, err := st.TeamAndMemberExist(ctx, dbq.TeamAndMemberExistParams{TeamID: teamID, OrgID: orgID, UserID: userID})
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("team or member not found: %w", apperr.ErrNotFound)
	}
	if member {
		return whileActive(ctx, tx, orgID, func(tx pgx.Tx) (bool, error) {
			n, err := newStore(tx).JoinTeam(ctx, dbq.JoinTeamParams{TeamID: teamID, OrgID: orgID, UserID: userID})
			return n > 0, err
		})
	}
	n, err := st.RemoveTeamMember(ctx, dbq.RemoveTeamMemberParams{TeamID: teamID, OrgID: orgID, UserID: userID})
	return n > 0, err
}
