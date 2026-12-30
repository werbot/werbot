package identity

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/principal"
)

// ApplyMapping matches the claims against rules; a regex is anchored at both
// ends and matches when any value of the claim does. teams holds every
// mapped team (true: the user belongs, false: not); role is the highest
// matching role ("admin" over "member"), "member" when role rules exist but
// none matches, "" without role rules.
func ApplyMapping(rules []ClaimMapping, claims map[string][]string) (teams map[uuid.UUID]bool, role string) {
	hasRoleRules := false
	for _, r := range rules {
		ok := matches(r.Regex, claims[r.Claim])
		switch {
		case r.TeamID != nil:
			if teams == nil {
				teams = map[uuid.UUID]bool{}
			}
			teams[*r.TeamID] = teams[*r.TeamID] || ok
		case r.Role != "":
			hasRoleRules = true
			if ok && role != principal.RoleAdmin {
				role = r.Role
			}
		}
	}
	if hasRoleRules && role == "" {
		role = principal.RoleMember
	}
	return teams, role
}

// matches reports whether any of values matches expr in full; an expr that
// does not compile matches nothing.
func matches(expr string, values []string) bool {
	re, err := MappingRegexp(expr)
	return err == nil && slices.ContainsFunc(values, re.MatchString)
}

// MappingRegexp compiles the regex of a mapping rule anchored at both ends.
// expr must compile on its own first, so it cannot close the anchoring group.
func MappingRegexp(expr string) (*regexp.Regexp, error) {
	if _, err := regexp.Compile(expr); err != nil {
		return nil, err
	}
	return regexp.Compile("^(?:" + expr + ")$")
}

// mappingDiff is what syncMapping changed; Role "" when the role stayed.
type mappingDiff struct {
	TeamsAdded, TeamsRemoved []uuid.UUID
	Role                     string
}

// syncMapping applies rules over claims to userID in orgID: only the teams
// the rules name change, and the role only to admin or member (an owner
// keeps the role). In an organization that is not active it only takes away; the
// next login after the resumption gives the rest.
func (s *Service) syncMapping(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, rules []ClaimMapping, claims map[string][]string) (mappingDiff, error) {
	teams, role := ApplyMapping(rules, claims)
	join, leave := splitTeams(teams)
	st := newStore(tx)
	var diff mappingDiff
	join, role, err := gives(ctx, st, orgID, join, role)
	if err != nil {
		return diff, err
	}
	if diff.TeamsAdded, err = st.AddExternalTeams(ctx, dbq.AddExternalTeamsParams{UserID: userID, OrgID: orgID, TeamIds: join}); err != nil {
		return diff, err
	}
	if diff.TeamsRemoved, err = st.RemoveExternalTeams(ctx, dbq.RemoveExternalTeamsParams{OrgID: orgID, UserID: userID, TeamIds: leave}); err != nil {
		return diff, err
	}
	if role != principal.RoleMember && role != principal.RoleAdmin {
		return diff, nil
	}
	_, err = st.SetExternalRole(ctx, dbq.SetExternalRoleParams{Role: role, OrgID: orgID, UserID: userID})
	switch {
	case err == nil:
		diff.Role = role
	case !errors.Is(err, pgx.ErrNoRows): // no row: an owner, or the role already
		return diff, err
	}
	return diff, nil
}

// gives is join and role, without the teams and the role admin when orgID is not
// active: it gives nothing then.
func gives(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, join []uuid.UUID, role string) ([]uuid.UUID, string, error) {
	if len(join) == 0 && role != principal.RoleAdmin {
		return join, role, nil
	}
	active, err := st.OrgActive(ctx, orgID)
	if active || err != nil {
		return join, role, err
	}
	if role == principal.RoleAdmin {
		role = ""
	}
	return nil, role, nil
}

// splitTeams is the teams to join and to leave.
func splitTeams(teams map[uuid.UUID]bool) (join, leave []uuid.UUID) {
	for id, member := range teams {
		if member {
			join = append(join, id)
		} else {
			leave = append(leave, id)
		}
	}
	return join, leave
}

// mappingClaims is the claims of id with "groups" taken from id.Groups.
func mappingClaims(id ExternalIdentity) map[string][]string {
	claims := maps.Clone(id.Claims)
	if claims == nil {
		claims = map[string][]string{}
	}
	claims["groups"] = id.Groups
	return claims
}
