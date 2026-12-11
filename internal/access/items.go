package access

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/sdk"
)

// itemKinds are the item kinds in the order Items lists them.
var itemKinds = []string{sdk.ItemAgentSponsorship, sdk.ItemBinding, sdk.ItemGrant, sdk.ItemTeamMember}

// itemResource is a resource of the organization with its labels.
type itemResource struct {
	target
	name string
}

// itemView is what Items reads of an organization: its resources in name
// order, bindings and team memberships, and the scope's teams and users.
type itemView struct {
	sc        sdk.AccessScope
	resources []itemResource
	names     map[uuid.UUID]string
	bindings  []dbq.ItemBindingsRow
	members   []dbq.ItemTeamMembersRow
	teams     map[uuid.UUID]bool // sc.Teams
	users     map[uuid.UUID]bool // the members of sc.Teams
}

// Items lists the rights of orgID within sc (see sdk.Access.Items), read
// in one read-only repeatable-read transaction. An unknown kind in
// sc.Kinds or a selector of both resource ids and labels is
// ErrInvalidArgument.
func (s *Service) Items(ctx context.Context, orgID uuid.UUID, sc sdk.AccessScope) ([]sdk.AccessItem, error) {
	if err := checkScope(sc); err != nil {
		return nil, err
	}
	var out []sdk.AccessItem
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.pool, opts, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		v, err := loadItemView(ctx, q, orgID, sc)
		if err != nil {
			return err
		}
		for _, k := range itemKinds {
			if len(sc.Kinds) > 0 && !slices.Contains(sc.Kinds, k) {
				continue
			}
			items, err := itemLoaders[k](ctx, q, orgID, v)
			if err != nil {
				return err
			}
			out = append(out, items...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(out, func(a, b sdk.AccessItem) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.SubjectName, b.SubjectName),
			strings.Compare(a.TargetName, b.TargetName), bytes.Compare(a.TargetID[:], b.TargetID[:]))
	})
	return out, nil
}

// checkScope refuses an unknown kind and a selector of both resource ids
// and labels.
func checkScope(sc sdk.AccessScope) error {
	for _, k := range sc.Kinds {
		if !slices.Contains(itemKinds, k) {
			return invalid("unknown item kind %q", k)
		}
	}
	if len(sc.Resources.ResourceIDs) > 0 && len(sc.Resources.Labels) > 0 {
		return invalid("set at most one of resource ids and labels")
	}
	return nil
}

func loadItemView(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, sc sdk.AccessScope) (*itemView, error) {
	res, err := q.ItemResources(ctx, orgID)
	if err != nil {
		return nil, err
	}
	v := &itemView{sc: sc, names: map[uuid.UUID]string{}, teams: map[uuid.UUID]bool{}, users: map[uuid.UUID]bool{}}
	for _, r := range res {
		ir := itemResource{target: target{ID: r.ID}, name: r.Name}
		if err := json.Unmarshal(r.Labels, &ir.Labels); err != nil {
			return nil, err
		}
		v.resources, v.names[r.ID] = append(v.resources, ir), r.Name
	}
	if v.bindings, err = q.ItemBindings(ctx, orgID); err != nil {
		return nil, err
	}
	if v.members, err = q.ItemTeamMembers(ctx, orgID); err != nil {
		return nil, err
	}
	for _, t := range sc.Teams {
		v.teams[t] = true
	}
	for _, m := range v.members {
		if v.teams[m.TeamID] {
			v.users[m.UserID] = true
		}
	}
	return v, nil
}

// subjectIn reports whether the subject of b is a scope team or a member
// of one.
func (v *itemView) subjectIn(b dbq.ItemBindingsRow) bool {
	if b.SubjectType == "team" {
		return len(v.sc.Teams) == 0 || v.teams[b.SubjectID]
	}
	return v.userIn(b.SubjectID)
}

// userIn reports whether userID is within the scope's teams.
func (v *itemView) userIn(userID uuid.UUID) bool { return len(v.sc.Teams) == 0 || v.users[userID] }

// narrowed reports a non-empty resource selector.
func (v *itemView) narrowed() bool {
	return len(v.sc.Resources.ResourceIDs) > 0 || len(v.sc.Resources.Labels) > 0
}

// picked reports whether the resource selector picks r.
func (v *itemView) picked(r itemResource) bool {
	return !v.narrowed() || Selector(v.sc.Resources).matches(r.target)
}

// reach returns the resources of set the selector picks, in name order.
func (v *itemView) reach(set map[uuid.UUID]bool) []uuid.UUID {
	var out []uuid.UUID
	for _, r := range v.resources {
		if set[r.ID] && v.picked(r) {
			out = append(out, r.ID)
		}
	}
	return out
}

// bindingSet is the set of resources binding b reaches; an empty label
// selector reaches none (policy.ExpandBindings).
func (v *itemView) bindingSet(b dbq.ItemBindingsRow) (map[uuid.UUID]bool, error) {
	set := map[uuid.UUID]bool{}
	if b.ResourceID != nil {
		set[*b.ResourceID] = true
		return set, nil
	}
	var sel map[string]string
	if err := json.Unmarshal(b.LabelSelector, &sel); err != nil {
		return nil, err
	}
	for _, r := range v.resources {
		if (Selector{Labels: sel}).matches(r.target) {
			set[r.ID] = true
		}
	}
	return set, nil
}

type itemLoader func(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, v *itemView) ([]sdk.AccessItem, error)

var itemLoaders = map[string]itemLoader{
	sdk.ItemBinding:          bindingItems,
	sdk.ItemTeamMember:       teamMemberItems,
	sdk.ItemGrant:            grantItems,
	sdk.ItemAgentSponsorship: agentItems,
}

// bindingItems: the bindings of the scope's teams and their members.
func bindingItems(_ context.Context, _ *dbq.Queries, _ uuid.UUID, v *itemView) ([]sdk.AccessItem, error) {
	var out []sdk.AccessItem
	for _, b := range v.bindings {
		if !v.subjectIn(b) {
			continue
		}
		set, err := v.bindingSet(b)
		if err != nil {
			return nil, err
		}
		ids := v.reach(set)
		if len(ids) == 0 && v.narrowed() {
			continue
		}
		out = append(out, sdk.AccessItem{Kind: sdk.ItemBinding, SubjectType: b.SubjectType, SubjectID: b.SubjectID, TargetID: b.ID,
			SubjectName: b.SubjectName, TargetName: v.bindingName(b), ResourceIDs: ids})
	}
	return out, nil
}

// bindingName is the resource name, or "labels:" and the sorted k=v pairs.
func (v *itemView) bindingName(b dbq.ItemBindingsRow) string {
	if b.ResourceID != nil {
		return v.names[*b.ResourceID]
	}
	var sel map[string]string
	_ = json.Unmarshal(b.LabelSelector, &sel) // bindingSet decoded it already
	pairs := make([]string, 0, len(sel))
	for _, k := range slices.Sorted(maps.Keys(sel)) {
		pairs = append(pairs, k+"="+sel[k])
	}
	return "labels:" + strings.Join(pairs, ",")
}

// teamMemberItems: the members of the scope's teams, each with the
// resources of the team's bindings.
func teamMemberItems(_ context.Context, _ *dbq.Queries, _ uuid.UUID, v *itemView) ([]sdk.AccessItem, error) {
	var out []sdk.AccessItem
	reached := map[uuid.UUID][]uuid.UUID{} // team → resources
	for _, m := range v.members {
		if len(v.sc.Teams) > 0 && !v.teams[m.TeamID] {
			continue
		}
		ids, ok := reached[m.TeamID]
		if !ok {
			var err error
			if ids, err = v.teamReach(m.TeamID); err != nil {
				return nil, err
			}
			reached[m.TeamID] = ids
		}
		if len(ids) == 0 && v.narrowed() {
			continue
		}
		out = append(out, sdk.AccessItem{Kind: sdk.ItemTeamMember, SubjectType: "user", SubjectID: m.UserID, TargetID: m.TeamID,
			SubjectName: m.Login, TargetName: m.TeamName, ResourceIDs: ids})
	}
	return out, nil
}

// teamReach is the union of the resources of teamID's bindings the
// selector picks.
func (v *itemView) teamReach(teamID uuid.UUID) ([]uuid.UUID, error) {
	set := map[uuid.UUID]bool{}
	for _, b := range v.bindings {
		if b.SubjectType != "team" || b.SubjectID != teamID {
			continue
		}
		bs, err := v.bindingSet(b)
		if err != nil {
			return nil, err
		}
		maps.Copy(set, bs)
	}
	return v.reach(set), nil
}

// grantItems: the live grants of the scope's users to picked resources.
func grantItems(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, v *itemView) ([]sdk.AccessItem, error) {
	rows, err := q.ItemGrants(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var out []sdk.AccessItem
	for _, g := range rows {
		ids := v.reach(map[uuid.UUID]bool{g.ResourceID: true})
		if len(ids) == 0 || !v.userIn(g.UserID) {
			continue
		}
		out = append(out, sdk.AccessItem{Kind: sdk.ItemGrant, SubjectType: "user", SubjectID: g.UserID, TargetID: g.ID,
			SubjectName: g.Login, TargetName: g.ResourceName, ResourceIDs: ids, ExpiresAt: &g.ExpiresAt})
	}
	return out, nil
}

// agentItems: the active agents of the scope's users; the resource
// selector does not apply.
func agentItems(ctx context.Context, q *dbq.Queries, orgID uuid.UUID, v *itemView) ([]sdk.AccessItem, error) {
	rows, err := q.ItemAgents(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var out []sdk.AccessItem
	for _, a := range rows {
		if v.userIn(a.SponsorUserID) {
			out = append(out, sdk.AccessItem{Kind: sdk.ItemAgentSponsorship, SubjectType: "user", SubjectID: a.SponsorUserID,
				TargetID: a.ID, SubjectName: a.Login, TargetName: a.Name})
		}
	}
	return out, nil
}
