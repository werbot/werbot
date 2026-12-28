package instance_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
	"github.com/werbot/werbot/sdk"
)

const freeOrgRefusal = "free organization limit reached: move an organization to a paid plan or delete one"

// cloudStand is a stand with the license features and the plan source, where
// every user creates organizations.
func cloudStand(t *testing.T, plans sdk.OrgPlans, features ...sdk.Feature) stand {
	t.Helper()
	s := stand{Server: werbottest.Start(t, werbottest.Options{Features: features, Plans: plans})}
	s.letUsersCreate(t)
	return s
}

func newCloud(t *testing.T) stand {
	t.Helper()
	return cloudStand(t, &werbottest.PlanMap{}, sdk.FeatureCloud)
}

func (s stand) setState(t *testing.T, org uuid.UUID, state sdk.PlanState) {
	t.Helper()
	s.SetPlan(t, org, sdk.Plan{Features: sdk.Features(), State: state})
}

// made creates an organization as hc and returns its id.
func (s stand) made(t *testing.T, hc *http.Client, name string) uuid.UUID {
	t.Helper()
	o, err := s.create(t, hc, name)
	require.NoError(t, err, name)
	id, err := uuid.Parse(o.GetId())
	require.NoError(t, err)
	return id
}

// ownsFree makes the member of a new organization the owner of n Free ones.
func (s stand) ownsFree(t *testing.T, name string, n int) (werbottest.Tenant, *http.Client, []uuid.UUID) {
	t.Helper()
	tn := s.NewOrg(t, name)
	hc := s.ClientAs(t, tn, tn.Member)
	owned := make([]uuid.UUID, n)
	for i := range owned {
		owned[i] = s.made(t, hc, "Free")
		s.setState(t, owned[i], sdk.PlanFree)
	}
	return tn, hc, owned
}

// refused is a creation as hc that the limit refuses and that writes nothing.
func (s stand) refused(t *testing.T, hc *http.Client) {
	t.Helper()
	orgs, events := s.count(t, "organization"), s.count(t, "audit_event")
	_, err := s.create(t, hc, "Fourth")
	assertCode(t, connect.CodeFailedPrecondition, freeOrgRefusal, err, "over the limit")
	assert.Equal(t, orgs, s.count(t, "organization"), "organizations")
	assert.Equal(t, events, s.count(t, "audit_event"), "audit events")
}

// TestFreeOrgLimit: in a cloud the owner of 3 Free organizations creates no
// fourth; a paid, past due, frozen or leaving one and one where the owner is
// disabled are not counted, a suspended one is.
func TestFreeOrgLimit(t *testing.T) {
	s := newCloud(t)
	_, hc, _ := s.ownsFree(t, "a", 3)
	s.refused(t, hc)

	plan := func(state sdk.PlanState) func(*testing.T, uuid.UUID, uuid.UUID) {
		return func(t *testing.T, org, _ uuid.UUID) { s.setState(t, org, state) }
	}
	for _, c := range []struct {
		name    string
		change  func(t *testing.T, org, user uuid.UUID)
		created bool
	}{
		{"paid", plan(sdk.PlanActive), true},
		{"past due", plan(sdk.PlanPastDue), true},
		{"frozen", plan(sdk.PlanFrozen), true},
		{"pending deletion", func(t *testing.T, org, _ uuid.UUID) {
			s.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '30 days' WHERE id = $1", org)
		}, true},
		{"disabled owner", func(t *testing.T, org, user uuid.UUID) {
			s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'removed' WHERE org_id = $1 AND user_id = $2", org, user)
		}, true},
		{"suspended", func(t *testing.T, org, _ uuid.UUID) {
			s.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", org)
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tn, hc, owned := s.ownsFree(t, "c", 3)
			c.change(t, owned[0], tn.Member)
			if c.created {
				s.made(t, hc, "Fourth")
				return
			}
			s.refused(t, hc)
		})
	}
}

// downPlans is a source of plans that answers for no organization.
type downPlans struct{}

func (downPlans) Plan(context.Context, uuid.UUID) (sdk.Plan, error) {
	return sdk.Plan{}, errors.New("plan source is down")
}

// TestFreeOrgLimitUnknownPlan: an organization whose plan cannot be read
// counts as Free.
func TestFreeOrgLimitUnknownPlan(t *testing.T) {
	s := cloudStand(t, downPlans{}, sdk.FeatureCloud)
	a := s.NewOrg(t, "a")
	hc := s.ClientAs(t, a, a.Member)
	for range 3 {
		s.made(t, hc, "Unknown")
	}
	s.refused(t, hc)
}

// TestFreeOrgLimitParallel: of two creations at once by an owner of 2 Free
// organizations exactly one succeeds. The test keeps audit events back until
// both transactions wait, so that neither can see the other's organization
// unless they take turns.
func TestFreeOrgLimitParallel(t *testing.T) {
	s := newCloud(t)
	tn, hc, _ := s.ownsFree(t, "a", 2)
	tx := s.held(t, "LOCK TABLE audit_event IN SHARE MODE")

	errs := make(chan error, 2)
	for range cap(errs) {
		go func() {
			_, err := s.create(t, hc, "Third")
			errs <- err
		}()
	}
	s.waiting(t, 2)
	require.NoError(t, tx.Commit(t.Context()))

	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	assertCode(t, connect.CodeFailedPrecondition, freeOrgRefusal, second, "the other one")
	assert.Equal(t, 3, s.count(t, "membership WHERE user_id = $1 AND role = 'owner'", tn.Member))
}

// TestFreeOrgLimitDoesNotApply: instance admins have no limit, nor has anybody
// without a cloud license or a plan source; organizations where the user is
// only an admin are not counted, and nothing of another owner changes.
func TestFreeOrgLimitDoesNotApply(t *testing.T) {
	t.Run("instance admin", func(t *testing.T) {
		s := newCloud(t)
		for range 4 {
			s.setState(t, s.made(t, s.Client, "Admin's"), sdk.PlanFree)
		}
	})
	t.Run("no cloud license", func(t *testing.T) {
		s := cloudStand(t, &werbottest.PlanMap{})
		_, hc, _ := s.ownsFree(t, "a", 3)
		s.made(t, hc, "Fourth")
	})
	t.Run("no plan source", func(t *testing.T) {
		s := cloudStand(t, nil, sdk.FeatureCloud)
		a := s.NewOrg(t, "a")
		hc := s.ClientAs(t, a, a.Member)
		for range 4 {
			s.made(t, hc, "Mine")
		}
	})
	t.Run("admin of another owner's", func(t *testing.T) {
		s := newCloud(t)
		b, _, theirs := s.ownsFree(t, "b", 3)
		a := s.NewOrg(t, "a")
		for _, org := range theirs {
			s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'admin')", org, a.Member)
		}
		rows := func() (out []map[string]int) {
			for _, org := range append(theirs, b.ID) {
				out = append(out, s.rows(t, org))
			}
			return out
		}
		before := rows()

		hc := s.ClientAs(t, a, a.Member)
		for range 3 {
			s.setState(t, s.made(t, hc, "Mine"), sdk.PlanFree)
		}
		s.refused(t, hc)
		assert.Equal(t, before, rows(), "rows of B")
	})
}
