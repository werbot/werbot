package access_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/sdk"
)

const setOrgState = "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1"

func setState(t *testing.T, sys *pgxpool.Pool, org uuid.UUID, state string) {
	t.Helper()
	_, err := sys.Exec(t.Context(), setOrgState, org, state)
	require.NoError(t, err)
}

// inactive are the states nobody votes in, with their refusals.
var inactive = map[string]error{orgstate.Suspended: orgstate.ErrSuspended, orgstate.Blocked: orgstate.ErrBlocked, orgstate.PendingDeletion: orgstate.ErrPendingDeletion}

// ballots are the ways to vote on approval id of f's organization.
func ballots(t *testing.T, svc *access.Service, pool *pgxpool.Pool, f dbtest.Fixture) map[string]func(id uuid.UUID, d string) error {
	return map[string]func(uuid.UUID, string) error{
		"in the console": func(id uuid.UUID, d string) error {
			_, err := svc.Decide(t.Context(), f.Principal(f.OwnerID), id, d == sdk.VoteApprove, "")
			return err
		},
		"through a channel": func(id uuid.UUID, d string) error {
			return svc.Approvals().Decide(orgOf(f), id, f.OwnerID, d, "", "slack")
		},
		"by a module": func(id uuid.UUID, d string) error {
			return inOrg(pool, f.OrgID, func(tx pgx.Tx) error {
				return svc.Approvals().AddVote(t.Context(), tx, id, sdk.Vote{UserID: f.OwnerID, Decision: d, Via: sdk.ViaOnCall})
			})
		},
	}
}

// TestDecideInactiveOrg: a waiting request of an organization that is not active
// gets no vote, no grant and no decision, through no way in; a module reads the
// refusal as sdk.ErrNotEligible. The request waits for its deadline or for the
// organization, and the requests of another organization are decided.
func TestDecideInactiveOrg(t *testing.T) {
	svc, pool, a, _, _ := newTestService(t)
	b := dbtest.Seed(t, pool)
	for _, f := range []dbtest.Fixture{a, b} {
		f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
		_, err := pool.Exec(t.Context(), "UPDATE approval_policy SET chat_approve = true WHERE org_id = $1", f.OrgID)
		require.NoError(t, err)
	}
	inB := ballots(t, svc, pool, b)
	for way, vote := range ballots(t, svc, pool, a) {
		for state, want := range inactive {
			t.Run(way+", "+state, func(t *testing.T) {
				setState(t, pool, a.OrgID, orgstate.Active)
				first, waits, other := pending(t, svc, a, a.MemberID), pending(t, svc, a, a.MemberID), pending(t, svc, b, b.MemberID)
				require.NoError(t, vote(first.ID, sdk.VoteApprove), "active")
				require.Len(t, grants(t, pool, first.ID), 1)

				setState(t, pool, a.OrgID, state)
				for _, d := range []string{sdk.VoteApprove, sdk.VoteDeny} {
					err := vote(waits.ID, d)
					require.ErrorIs(t, err, want, d)
					assert.ErrorIs(t, err, apperr.ErrFailedPrecondition)
					if way != "in the console" {
						assert.ErrorIs(t, err, sdk.ErrNotEligible, d)
					}
				}
				assert.Empty(t, votes(t, pool, waits.ID))
				assert.Empty(t, grants(t, pool, waits.ID))
				assert.Equal(t, access.StatusPending, status(t, pool, waits.ID))
				require.NoError(t, inB[way](other.ID, sdk.VoteApprove), "organization B")

				setState(t, pool, a.OrgID, orgstate.Active)
				require.NoError(t, vote(waits.ID, sdk.VoteApprove), "resumed")
				assert.Len(t, grants(t, pool, waits.ID), 1)
			})
		}
	}
}

// TestVoteDuringSuspension: a vote that a suspension overtakes waits for it and is
// refused; one that came first is in, and the suspension waits for it.
func TestVoteDuringSuspension(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	suspend := func() error {
		_, err := pool.Exec(t.Context(), setOrgState, f.OrgID, orgstate.Suspended)
		return err
	}
	vote := func(id uuid.UUID) func() error {
		return func() error {
			_, err := svc.Decide(t.Context(), f.Principal(f.OwnerID), id, true, "")
			return err
		}
	}
	voted := pending(t, svc, f, f.MemberID)
	first, second := dbtest.InOrder(t, pool, vote(voted.ID), suspend, "SELECT 1 FROM approval WHERE id = $1 FOR UPDATE", voted.ID)
	require.NoError(t, first)
	require.NoError(t, second)
	assert.Equal(t, access.StatusApproved, status(t, pool, voted.ID))

	setState(t, pool, f.OrgID, orgstate.Active)
	late := pending(t, svc, f, f.MemberID)
	first, second = dbtest.InOrder(t, pool, suspend, vote(late.ID), "SELECT 1 FROM organization WHERE id = $1 FOR UPDATE", f.OrgID)
	require.NoError(t, first)
	require.ErrorIs(t, second, orgstate.ErrSuspended)
	assert.Equal(t, access.StatusPending, status(t, pool, late.ID))
}

// TestCommandApprovalInactiveOrg: a session that has not ended yet gets no command
// approval, neither a new one nor the approved one a query would reuse.
func TestCommandApprovalInactiveOrg(t *testing.T) {
	svc, pool, a, q, _ := newTestService(t)
	b := dbtest.Seed(t, pool)
	asType(t, pool, a.ResourceID, "mysql")
	for name, providers := range map[string]bool{"without context providers": false, "with context providers": true} {
		t.Run(name, func(t *testing.T) {
			if providers {
				svc.AddPolicyContext(&testContext{name: "risk"}, func(context.Context, uuid.UUID) bool { return true }, func() {})
			}
			for state, want := range inactive {
				setState(t, pool, a.OrgID, orgstate.Active)
				in := commandInput(a)
				in.Command += " -- " + name + state
				approved := requestCommand(t, svc, in)
				_, err := svc.Decide(t.Context(), a.Principal(a.OwnerID), approved.ID, true, "")
				require.NoError(t, err)
				require.Equal(t, access.StatusApproved, requestCommand(t, svc, in).Status, "active: reused")
				q.Reset()

				setState(t, pool, a.OrgID, state)
				_, err = svc.RequestCommandApproval(t.Context(), in)
				require.ErrorIs(t, err, want, "the approved command")
				in.Command += "; drop"
				_, err = svc.RequestCommandApproval(t.Context(), in)
				require.ErrorIs(t, err, want, "a new command")
				assert.Empty(t, q.Sent())
				requestCommand(t, svc, commandInput(b))
			}
		})
	}
}

// TestBindInactiveOrg: an organization that is not active gets no binding.
func TestBindInactiveOrg(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	bind := func() error {
		_, err := svc.Create(as(f, f.OwnerID), f.OrgID, access.CreateInput{SubjectType: "user", SubjectID: f.MemberID, ResourceID: &f.ResourceID})
		return err
	}
	require.NoError(t, bind(), "active")
	for state, want := range inactive {
		setState(t, pool, f.OrgID, state)
		require.ErrorIs(t, bind(), want, state)
	}
}
