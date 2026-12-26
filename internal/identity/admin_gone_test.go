package identity

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestAdminGoneWhileWaiting: an admin changes the role of mallory, removes mallory and
// enables mallory. While the call waits, for its place or for the locks of the owners, the
// admin is removed, demoted or disabled: the call is refused and changes nothing. An admin
// who stays gets through, also one who became an owner.
func TestAdminGoneWhileWaiting(t *testing.T) {
	losses := map[string]string{
		"stays":    "SELECT FROM membership WHERE org_id = $1 AND user_id = $2",
		"promoted": "UPDATE membership SET role = 'owner' WHERE org_id = $1 AND user_id = $2",
		"removed":  "DELETE FROM membership WHERE org_id = $1 AND user_id = $2",
		"demoted":  "UPDATE membership SET role = 'member' WHERE org_id = $1 AND user_id = $2",
		"disabled": "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2",
	}
	s := newCommonStand(t, 0)
	s.svc.changes = dbx.NewPlaces(3, 1)
	calls := map[string]struct {
		call      func(ctx context.Context, p principal.Principal, user uuid.UUID) error
		disabled  bool
		done, not string // the event, and mallory when nothing changed
	}{
		"role": {func(ctx context.Context, _ principal.Principal, user uuid.UUID) error {
			return s.svc.UpdateMemberRole(ctx, user, principal.RoleAdmin)
		}, false, "member.role_update", "member true"},
		"remove": {func(ctx context.Context, _ principal.Principal, user uuid.UUID) error {
			return s.svc.RemoveMember(ctx, user)
		},
			false, "member.remove", "member true"},
		"enable": {func(ctx context.Context, p principal.Principal, user uuid.UUID) error {
			return s.svc.ReactivateMember(ctx, p, user)
		}, true, "member.reactivate", "member false"},
	}
	for name, c := range calls {
		for loss, sql := range losses {
			for _, forPlace := range []bool{true, false} {
				t.Run(name+", "+loss+map[bool]string{true: ", waits for a place", false: ", waits for the locks"}[forPlace], func(t *testing.T) {
					admin, mallory := dbtest.User(t, s.sys, s.a.ID, principal.RoleAdmin), dbtest.User(t, s.sys, s.a.ID, principal.RoleMember)
					if c.disabled {
						_, err := s.sys.Exec(t.Context(), losses["disabled"], s.a.ID, mallory)
						require.NoError(t, err)
					}
					p := principal.Principal{UserID: admin, OrgID: s.a.ID, Role: principal.RoleAdmin}
					run := func() error { return c.call(principal.With(t.Context(), p), p, mallory) }
					lose := lock(sql, s.a.ID, admin)
					var err error
					if forPlace {
						free := s.takePlace(t, s.a.ID)
						done := make(chan error, 1)
						go func() { done <- run() }()
						tx, beginErr := s.sys.Begin(t.Context())
						require.NoError(t, beginErr)
						require.NoError(t, lose(tx))
						require.NoError(t, tx.Commit(t.Context()))
						require.Empty(t, done)
						free()
						err = <-done
					} else {
						err = lockedDuring(t, s.sys, run, "", lock("SELECT FROM membership WHERE org_id = $1 AND role = 'owner' FOR UPDATE", s.a.ID), lose)
					}
					events := count(t, s.sys, "SELECT count(*) FROM audit_event WHERE target_id = $1 AND action = $2", mallory.String(), c.done)
					if loss == "stays" || loss == "promoted" {
						require.NoError(t, err)
						assert.Equal(t, 1, events)
						return
					}
					require.ErrorIs(t, err, apperr.ErrPermissionDenied)
					assert.EqualError(t, err, "no longer an admin: permission denied")
					var is string
					require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT role || ' ' || (disabled_at IS NULL) FROM membership WHERE org_id = $1 AND user_id = $2", s.a.ID, mallory).Scan(&is))
					assert.Equal(t, c.not, is)
					assert.Zero(t, count(t, s.sys, "SELECT count(*) FROM audit_event WHERE target_id = $1", mallory.String()))
				})
			}
		}
	}
}

// TestDirectoryDemotesWhileWaiting: an admin removes mallory or changes her role, and the
// call waits for the owners or for the row of mallory. Meanwhile a sign-in with a mapping
// makes the admin a member, for which it takes neither the queue nor the owners: the call
// is refused and changes nothing. An admin whom the mapping leaves as is gets through.
func TestDirectoryDemotesWhileWaiting(t *testing.T) {
	s := newCommonStand(t, 0)
	s.svc.changes = dbx.NewPlaces(3, 1)
	ref := IdPRef{OrgID: s.a.ID, IdPID: uuid.New(), Mapping: []ClaimMapping{{Claim: "groups", Regex: "admins", Role: principal.RoleAdmin}}}
	calls := map[string]func(ctx context.Context, user uuid.UUID) error{
		"remove": s.svc.RemoveMember,
		"role": func(ctx context.Context, user uuid.UUID) error {
			return s.svc.UpdateMemberRole(ctx, user, principal.RoleAdmin)
		},
	}
	b := s.rows(t, s.b.ID)
	for name, call := range calls {
		for _, waitFor := range []string{"the owners", "mallory"} {
			for _, group := range []string{"admins", "nobody"} {
				t.Run(name+", waits for "+waitFor+", "+group, func(t *testing.T) {
					admin, mallory := dbtest.User(t, s.sys, s.a.ID, principal.RoleAdmin), dbtest.User(t, s.sys, s.a.ID, principal.RoleMember)
					ctx := principal.With(t.Context(), principal.Principal{UserID: admin, OrgID: s.a.ID, Role: principal.RoleAdmin})
					held := lock("SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR SHARE", s.a.ID, mallory)
					if waitFor == "the owners" {
						held = lock("SELECT FROM membership WHERE org_id = $1 AND role = 'owner' FOR SHARE", s.a.ID)
					}
					err := lockedDuring(t, s.sys, func() error { return call(ctx, mallory) }, "", held, func(pgx.Tx) error {
						return dbx.InOrg(t.Context(), s.app, s.a.ID, uuid.Nil, func(tx pgx.Tx) error {
							return s.svc.ApplyRoleMapping(t.Context(), tx, ref, admin, []string{group})
						})
					})
					if group == "admins" {
						require.NoError(t, err)
						return
					}
					assert.EqualError(t, err, "no longer an admin: permission denied")
					assert.Equal(t, principal.RoleMember, roleOf(t, s.sys, s.a.ID, mallory))
					assert.Zero(t, count(t, s.sys, "SELECT count(*) FROM audit_event WHERE target_id = $1", mallory.String()))
				})
			}
		}
	}
	assert.Equal(t, b, s.rows(t, s.b.ID))
}
