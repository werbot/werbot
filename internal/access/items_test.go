package access_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// bind inserts a binding of subject to resource or, with resource nil, to
// the label selector selector (trusted JSON of the test).
func bind(t *testing.T, pool *pgxpool.Pool, f dbtest.Fixture, subjectType string, subject uuid.UUID, resource *uuid.UUID, selector string) uuid.UUID {
	t.Helper()
	var sel *string
	if resource == nil {
		sel = &selector
	}
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, label_selector, created_by)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6) RETURNING id`,
		f.OrgID, subjectType, subject, resource, sel, f.OwnerID).Scan(&id))
	return id
}

// namedTeam inserts the team name of f's organization with members.
func namedTeam(t *testing.T, pool *pgxpool.Pool, f dbtest.Fixture, name string, members ...uuid.UUID) uuid.UUID {
	t.Helper()
	id := dbtest.Team(t, pool, f.OrgID, members...)
	_, err := pool.Exec(context.Background(), "UPDATE team SET name = $1 WHERE id = $2", name, id)
	require.NoError(t, err)
	return id
}

// itemsWorld: the member (alice) has a binding to db-1, a live grant to
// db-2 (and an expired one), the team ops with a binding to env=prod, an
// active agent and a frozen one.
type itemsWorld struct {
	f                         dbtest.Fixture
	db1, db2, prod1, prod2    uuid.UUID
	binding, teamBinding, ops uuid.UUID
	grant, agent              uuid.UUID
}

func seedItems(t *testing.T, pool *pgxpool.Pool, f dbtest.Fixture) itemsWorld {
	t.Helper()
	w := itemsWorld{f: f}
	w.db1 = dbtest.Resource(t, pool, f.OrgID, "db-1", nil)
	w.db2 = dbtest.Resource(t, pool, f.OrgID, "db-2", nil)
	w.prod1 = dbtest.Resource(t, pool, f.OrgID, "prod-1", map[string]string{"env": "prod"})
	w.prod2 = dbtest.Resource(t, pool, f.OrgID, "prod-2", map[string]string{"env": "prod", "tier": "db"})
	w.binding = bind(t, pool, f, "user", f.MemberID, &w.db1, "")
	w.ops = namedTeam(t, pool, f, "ops", f.MemberID)
	w.teamBinding = bind(t, pool, f, "team", w.ops, nil, `{"env": "prod"}`)
	w.grant = f.Grant(t, pool, f.MemberID, w.db2, time.Hour)
	f.Grant(t, pool, f.MemberID, w.db1, -time.Hour)
	w.agent = dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	frozen := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "codex")
	_, err := pool.Exec(context.Background(), "UPDATE agent SET status = 'frozen' WHERE id = $1", frozen)
	require.NoError(t, err)
	return w
}

// of keeps the items of subject.
func of(items []sdk.AccessItem, subject uuid.UUID) []sdk.AccessItem {
	return slices.DeleteFunc(slices.Clone(items), func(i sdk.AccessItem) bool { return i.SubjectID != subject })
}

func kinds(items []sdk.AccessItem) []string {
	out := []string{}
	for _, i := range items {
		out = append(out, i.Kind)
	}
	return out
}

// TestItemsKinds: every kind of right is listed once, with names, resources
// and expiry; an expired grant and a frozen agent are not rights.
func TestItemsKinds(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	w := seedItems(t, pool, f)

	items, err := svc.Items(t.Context(), f.OrgID, sdk.AccessScope{})
	require.NoError(t, err)
	alice := of(items, f.MemberID)
	require.Equal(t, []string{"agent_sponsorship", "binding", "grant", "team_member"}, kinds(alice), "ordered by kind")

	agent, binding, grant, member := alice[0], alice[1], alice[2], alice[3]
	assert.Equal(t, w.agent, agent.TargetID)
	assert.Equal(t, "claude", agent.TargetName)
	assert.Empty(t, agent.ResourceIDs)

	assert.Equal(t, sdk.AccessItem{Kind: sdk.ItemBinding, SubjectType: "user", SubjectID: f.MemberID, TargetID: w.binding,
		SubjectName: binding.SubjectName, TargetName: "db-1", ResourceIDs: []uuid.UUID{w.db1}}, binding)
	assert.NotEmpty(t, binding.SubjectName, "the login")

	assert.Equal(t, w.grant, grant.TargetID)
	assert.Equal(t, "db-2", grant.TargetName)
	assert.Equal(t, []uuid.UUID{w.db2}, grant.ResourceIDs)
	require.NotNil(t, grant.ExpiresAt)
	assert.WithinDuration(t, time.Now().Add(time.Hour), *grant.ExpiresAt, time.Minute)

	assert.Equal(t, w.ops, member.TargetID)
	assert.Equal(t, "ops", member.TargetName)
	assert.Equal(t, []uuid.UUID{w.prod1, w.prod2}, member.ResourceIDs, "the resources of the team's bindings")

	team := of(items, w.ops)
	require.Len(t, team, 1)
	assert.Equal(t, sdk.AccessItem{Kind: sdk.ItemBinding, SubjectType: "team", SubjectID: w.ops, TargetID: w.teamBinding,
		SubjectName: "ops", TargetName: "labels:env=prod", ResourceIDs: []uuid.UUID{w.prod1, w.prod2}}, team[0])
}

// TestItemsScope: a resource selector keeps only the rights that reach its
// resources and narrows their resources; teams keep their members' rights;
// kinds keep their kind; an unknown kind is refused.
func TestItemsScope(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	w := seedItems(t, pool, f)
	list := func(sc sdk.AccessScope) []sdk.AccessItem {
		t.Helper()
		items, err := svc.Items(t.Context(), f.OrgID, sc)
		require.NoError(t, err)
		return items
	}

	byLabel := list(sdk.AccessScope{Resources: sdk.ResourceSelector{Labels: map[string]string{"env": "prod", "tier": "db"}}})
	require.Equal(t, []string{"agent_sponsorship", "team_member"}, kinds(of(byLabel, f.MemberID)))
	assert.Equal(t, []uuid.UUID{w.prod2}, of(byLabel, f.MemberID)[1].ResourceIDs)
	require.Len(t, of(byLabel, w.ops), 1)
	assert.Equal(t, []uuid.UUID{w.prod2}, of(byLabel, w.ops)[0].ResourceIDs)

	byID := list(sdk.AccessScope{Resources: sdk.ResourceSelector{ResourceIDs: []uuid.UUID{w.db1}}})
	assert.Equal(t, []string{"agent_sponsorship", "binding"}, kinds(of(byID, f.MemberID)))
	assert.Empty(t, of(byID, w.ops), "the team binding reaches no db-1")

	other := namedTeam(t, pool, f, "dev", f.OtherMemberID)
	bind(t, pool, f, "user", f.OtherMemberID, &w.db1, "")
	f.Grant(t, pool, f.OtherMemberID, w.db2, time.Hour)
	dbtest.Agent(t, pool, f.OrgID, f.OtherMemberID, "gemini")
	all := list(sdk.AccessScope{})
	require.Equal(t, []string{"agent_sponsorship", "binding", "grant", "team_member"}, kinds(of(all, f.OtherMemberID)), "positive control")
	ops := list(sdk.AccessScope{Teams: []uuid.UUID{w.ops}})
	assert.Empty(t, of(ops, f.OtherMemberID), "not a member of ops")
	assert.Empty(t, of(ops, other))
	assert.Len(t, of(ops, f.MemberID), 4)
	assert.Len(t, of(ops, w.ops), 1)

	grants := list(sdk.AccessScope{Kinds: []string{sdk.ItemGrant}})
	assert.Equal(t, []string{"grant", "grant"}, kinds(grants))

	_, err := svc.Items(t.Context(), f.OrgID, sdk.AccessScope{Kinds: []string{"x"}})
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)
	both, err := svc.Items(t.Context(), f.OrgID, sdk.AccessScope{
		Resources: sdk.ResourceSelector{ResourceIDs: []uuid.UUID{w.prod1}, Labels: map[string]string{"env": "prod"}}})
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument, "a selector of resource ids and labels")
	assert.Nil(t, both)
}

// TestItemsOrgScoped: the rights of another organization are never listed,
// not even through a team or resource id of it in the scope, and a label
// binding never reaches its resources.
func TestItemsOrgScoped(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	w := seedItems(t, pool, f)
	b := dbtest.Seed(t, pool)
	bw := seedItems(t, pool, b)

	items, err := svc.Items(t.Context(), f.OrgID, sdk.AccessScope{})
	require.NoError(t, err)
	require.NotEmpty(t, of(items, f.MemberID), "positive control")
	assert.Empty(t, of(items, b.MemberID))
	assert.Empty(t, of(items, bw.ops))
	require.Equal(t, []uuid.UUID{w.prod1, w.prod2}, of(items, w.ops)[0].ResourceIDs, "positive control: own labelled resources")
	foreignRes := []uuid.UUID{b.ResourceID, bw.db1, bw.db2, bw.prod1, bw.prod2}
	for _, it := range items {
		for _, r := range it.ResourceIDs {
			assert.NotContains(t, foreignRes, r, "%s %s reaches a resource of another organization", it.Kind, it.TargetName)
		}
	}

	foreign, err := svc.Items(t.Context(), f.OrgID, sdk.AccessScope{Teams: []uuid.UUID{bw.ops},
		Resources: sdk.ResourceSelector{ResourceIDs: []uuid.UUID{bw.db1, bw.prod1}}})
	require.NoError(t, err)
	assert.Empty(t, foreign)
}
