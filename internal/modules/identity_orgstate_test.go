package modules

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// TestHostIdentityOrgInactive: a call of Host.Identity that gives access is
// ErrOrgInactive in an organization that is not active; the transaction stays
// usable where the sdk says so. The same calls pass in an active organization,
// also in one beside an inactive one, and removing a person from a team passes in
// every state.
func TestHostIdentityOrgInactive(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	svc := identity.New(pool, nil, identity.Config{Logger: slog.New(slog.DiscardHandler)})
	noop := func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) error { return nil }
	svc.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: noop, EndAgentRuns: noop,
		TerminateSessions: func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID, string) (int, int, error) { return 0, 0, nil }})
	id := keepHost(t, Config{Pool: pool, Identity: svc}, sdk.Module{Name: "t"}).Identity()
	a, b := dbtest.Seed(t, pool), dbtest.Seed(t, pool)
	inOrg := func(org uuid.UUID, fn func(tx pgx.Tx) error) error {
		return dbx.InOrg(t.Context(), pool, org, uuid.Nil, fn)
	}
	teams := map[uuid.UUID]uuid.UUID{}
	for _, f := range []dbtest.Fixture{a, b} {
		require.NoError(t, inOrg(f.OrgID, func(tx pgx.Tx) (err error) {
			teams[f.OrgID], err = id.CreateTeam(t.Context(), tx, f.OrgID, "ops")
			return err
		}))
		_, err := sys.Exec(t.Context(), "UPDATE membership SET disabled_at = now(), disabled_reason = 'ssf' WHERE org_id = $1 AND user_id = $2", f.OrgID, f.OtherMemberID)
		require.NoError(t, err)
	}
	undo := errors.New("undo") // rolls each transaction back
	calls := map[string]func(ctx context.Context, tx pgx.Tx, f dbtest.Fixture) error{
		"Reactivate": func(ctx context.Context, tx pgx.Tx, f dbtest.Fixture) error {
			return id.Reactivate(ctx, tx, f.OrgID, f.OtherMemberID, "scim:x")
		},
		"ApplyRoleMapping": func(ctx context.Context, tx pgx.Tx, f dbtest.Fixture) error {
			ref := sdk.IdPRef{OrgID: f.OrgID, IdPID: uuid.New(), Mapping: []sdk.ClaimMapping{{Claim: "groups", Regex: "a", Role: "admin"}}}
			return id.ApplyRoleMapping(ctx, tx, ref, f.MemberID, []string{"a"})
		},
		"ApplyRoleMappings": func(ctx context.Context, tx pgx.Tx, f dbtest.Fixture) error {
			ref := sdk.IdPRef{OrgID: f.OrgID, IdPID: uuid.New(), Mapping: []sdk.ClaimMapping{{Claim: "groups", Regex: "a", Role: "admin"}}}
			return id.ApplyRoleMappings(ctx, tx, ref, map[uuid.UUID][]string{f.MemberID: {"a"}})
		},
		"SetTeamMembers": func(ctx context.Context, tx pgx.Tx, f dbtest.Fixture) error {
			return id.SetTeamMembers(ctx, tx, f.OrgID, teams[f.OrgID], []uuid.UUID{f.MemberID}, true)
		},
		"SetTeamMember": func(ctx context.Context, tx pgx.Tx, f dbtest.Fixture) error {
			return id.SetTeamMember(ctx, tx, f.OrgID, teams[f.OrgID], f.MemberID, true)
		},
	}
	try := func(f dbtest.Fixture) map[string]error {
		out := map[string]error{}
		for name, call := range calls {
			require.ErrorIs(t, inOrg(f.OrgID, func(tx pgx.Tx) error {
				out[name] = call(t.Context(), tx, f)
				var one int
				require.NoError(t, tx.QueryRow(t.Context(), "SELECT 1").Scan(&one), "%s keeps tx usable", name)
				require.NoError(t, id.SetTeamMember(t.Context(), tx, f.OrgID, teams[f.OrgID], f.MemberID, false), "removal")
				return undo
			}), undo, name)
		}
		require.ErrorIs(t, dbx.System(t.Context(), pool, dbx.ReasonModule, func(tx pgx.Tx) error {
			_, _, out["Provision"] = id.Provision(t.Context(), tx, f.OrgID, sdk.ProvisionInput{Email: "new@example.com"})
			return undo
		}), undo)
		_, out["ExternalLogin"] = id.ExternalLogin(t.Context(), sdk.IdPRef{OrgID: f.OrgID, IdPID: uuid.New(), Kind: "saml", AllowSignup: true,
			Lookup: func(context.Context, string) (uuid.UUID, bool, error) { return uuid.Nil, false, nil },
			Link:   func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }},
			sdk.ExternalIdentity{Subject: "s", Email: uuid.NewString() + "@example.com", EmailVerified: true}, "ua")
		return out
	}
	for name, err := range try(a) {
		require.NoError(t, err, "control: %s in an active organization", name)
	}
	for _, state := range []string{
		"state = 'suspended'", "state = 'pending_deletion', purge_after = now()", "purge_started_at = now()",
	} {
		_, err := sys.Exec(t.Context(), "UPDATE organization SET "+state+" WHERE id = $1", a.OrgID)
		require.NoError(t, err)
		for name, err := range try(a) {
			assert.ErrorIs(t, err, sdk.ErrOrgInactive, "%s: %s", name, state)
			assert.NotErrorIs(t, err, sdk.ErrLimitReached, name)
		}
	}
	for name, err := range try(b) {
		assert.NoError(t, err, "B: %s", name)
	}
}
