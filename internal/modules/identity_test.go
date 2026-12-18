package modules

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// TestHostIdentityMapsErrors: errors of Host.Identity match sdk errors; the
// core text stays.
func TestHostIdentityMapsErrors(t *testing.T) {
	for core, want := range map[error]error{
		identity.ErrLastOwner:                              sdk.ErrLastOwner,
		fmt.Errorf("member: %w", apperr.ErrNotFound):       sdk.ErrNotFound,
		fmt.Errorf("team: %w", apperr.ErrAlreadyExists):    sdk.ErrAlreadyExists,
		fmt.Errorf("email: %w", apperr.ErrInvalidArgument): sdk.ErrInvalidArgument,
	} {
		err := sdkErr(core)
		require.ErrorIs(t, err, want, core.Error())
		assert.Equal(t, want.Error()+": "+core.Error(), err.Error())
	}
	other := errors.New("db down")
	assert.Equal(t, other, sdkErr(other), "other errors pass as they are")
	assert.NoError(t, sdkErr(nil))

	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	svc := identity.New(pool, nil, identity.Config{Logger: slog.New(slog.DiscardHandler)})
	noop := func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) error { return nil }
	svc.SetDeprovisionDeps(identity.DeprovisionDeps{RevokeAccess: noop, EndAgentRuns: noop,
		TerminateSessions: func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID, string) error { return nil }})
	id := keepHost(t, Config{Pool: pool, Identity: svc}, sdk.Module{Name: "t"}).Identity()
	inTx := func(fn func(ctx context.Context, tx pgx.Tx) error) error {
		return dbx.InOrg(t.Context(), pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error { return fn(t.Context(), tx) })
	}

	// Provision finds and creates users outside the organization: the
	// caller's tx is a system tx (Host.System).
	require.NoError(t, dbx.System(t.Context(), pool, dbx.ReasonModule, func(tx pgx.Tx) error {
		_, _, err := id.Provision(t.Context(), tx, f.OrgID, sdk.ProvisionInput{Email: "new@example.com"})
		return err
	}), "positive control")
	var team uuid.UUID
	require.NoError(t, inTx(func(ctx context.Context, tx pgx.Tx) (err error) {
		team, err = id.CreateTeam(ctx, tx, f.OrgID, "ops")
		return err
	}), "positive control")
	ghost := uuid.New()
	for _, c := range []struct {
		method string
		call   func(ctx context.Context, tx pgx.Tx) error
		want   error
	}{
		{"Deprovision", func(ctx context.Context, tx pgx.Tx) error {
			return id.Deprovision(ctx, tx, f.OrgID, f.OwnerID, sdk.ReasonSCIM, "scim:x")
		}, sdk.ErrLastOwner},
		{"Deprovision", func(ctx context.Context, tx pgx.Tx) error {
			return id.Deprovision(ctx, tx, f.OrgID, ghost, sdk.ReasonSCIM, "scim:x")
		}, sdk.ErrNotFound},
		{"Reactivate", func(ctx context.Context, tx pgx.Tx) error { return id.Reactivate(ctx, tx, f.OrgID, ghost, "scim:x") }, sdk.ErrNotFound},
		{"RevokeSessions", func(ctx context.Context, tx pgx.Tx) error {
			return id.RevokeSessions(ctx, tx, f.OrgID, f.MemberID, "bogus")
		}, sdk.ErrInvalidArgument},
		{"Provision", func(ctx context.Context, tx pgx.Tx) error {
			_, _, err := id.Provision(ctx, tx, f.OrgID, sdk.ProvisionInput{})
			return err
		}, sdk.ErrInvalidArgument},
		{"ApplyRoleMapping", func(ctx context.Context, tx pgx.Tx) error {
			ref := sdk.IdPRef{OrgID: f.OrgID, IdPID: uuid.New(), Mapping: []sdk.ClaimMapping{{Claim: "groups", Regex: "a", Role: "admin"}}}
			return id.ApplyRoleMapping(ctx, tx, ref, ghost, []string{"a"})
		}, nil}, // a non-member is left alone: no error to map
		{"CreateTeam", func(ctx context.Context, tx pgx.Tx) error {
			_, err := id.CreateTeam(ctx, tx, f.OrgID, "ops")
			return err
		}, sdk.ErrAlreadyExists},
		{"RenameTeam", func(ctx context.Context, tx pgx.Tx) error { return id.RenameTeam(ctx, tx, f.OrgID, ghost, "x") }, sdk.ErrNotFound},
		{"DeleteTeam", func(ctx context.Context, tx pgx.Tx) error { return id.DeleteTeam(ctx, tx, f.OrgID, ghost) }, sdk.ErrNotFound},
		{"SetTeamMember", func(ctx context.Context, tx pgx.Tx) error {
			return id.SetTeamMember(ctx, tx, f.OrgID, team, ghost, true)
		}, sdk.ErrNotFound},
	} {
		err := inTx(c.call)
		if c.want == nil {
			assert.NoError(t, err, c.method)
			continue
		}
		require.ErrorIs(t, err, c.want, c.method)
	}
	err := inTx(func(ctx context.Context, tx pgx.Tx) error {
		return id.Deprovision(ctx, tx, f.OrgID, f.OwnerID, sdk.ReasonSCIM, "scim:x")
	})
	assert.EqualError(t, err, "sdk: last owner cannot be disabled: last owner cannot be disabled: failed precondition")
}

// TestHostIdentityUserByVerifiedEmail: modules find a verified member of the
// organization by email in their transaction; an unverified one is no match.
func TestHostIdentityUserByVerifiedEmail(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	svc := identity.New(pool, nil, identity.Config{Logger: slog.New(slog.DiscardHandler)})
	id := keepHost(t, Config{Pool: pool, Identity: svc}, sdk.Module{Name: "t"}).Identity()
	_, err := sys.Exec(t.Context(), "UPDATE users SET email_verified_at = now() WHERE id = $1", f.MemberID)
	require.NoError(t, err)
	lookup := func(userID uuid.UUID) (got uuid.UUID, ok bool) {
		var email string
		require.NoError(t, sys.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", userID).Scan(&email))
		require.NoError(t, dbx.InOrg(t.Context(), pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) (err error) {
			got, ok, err = id.UserByVerifiedEmail(t.Context(), tx, f.OrgID, email)
			return err
		}))
		return got, ok
	}

	got, ok := lookup(f.MemberID)
	assert.True(t, ok, "verified member")
	assert.Equal(t, f.MemberID, got)
	got, ok = lookup(f.OwnerID)
	assert.False(t, ok, "unverified member")
	assert.Equal(t, uuid.Nil, got)
}
