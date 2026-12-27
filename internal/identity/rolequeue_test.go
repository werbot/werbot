package identity

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// mapped are the ways in which a mapping changes the role and the teams of user, whom the
// provider puts into groups.
func mapped(s commonStand, rules []ClaimMapping) map[string]func(ctx context.Context, user uuid.UUID, groups ...string) error {
	ref := IdPRef{OrgID: s.a.ID, IdPID: uuid.New(), Kind: "ldap", Mapping: rules, Link: func(context.Context, pgx.Tx, uuid.UUID, string) error { return nil }}
	return map[string]func(context.Context, uuid.UUID, ...string) error{
		"sign-in": func(ctx context.Context, user uuid.UUID, groups ...string) error {
			ref := ref
			ref.Lookup = func(context.Context, string) (uuid.UUID, bool, error) { return user, true, nil }
			_, err := s.svc.ExternalLogin(ctx, ref, ExternalIdentity{Subject: "x", Groups: groups}, "test")
			return err
		},
		"recheck": func(ctx context.Context, user uuid.UUID, groups ...string) error {
			return s.svc.applyRecheck(ctx, &fakeConnector{kind: "ldap"}, sdk.ExternalLink{Ref: ref, UserID: user, Subject: "x"}, sdk.RecheckResult{Active: true, Groups: groups})
		},
	}
}

var adminRule = ClaimMapping{Claim: "groups", Regex: "admins", Role: principal.RoleAdmin}

// TestMappingPassesOverlappingStarts: session starts of an admin overlap without a gap. A
// sign-in and a recheck that end the role wait only for those before them. B stays as it is.
func TestMappingPassesOverlappingStarts(t *testing.T) {
	s := newCommonStand(t, 0)
	b := s.rows(t, s.b.ID)
	for name, run := range mapped(s, []ClaimMapping{adminRule}) {
		t.Run(name, func(t *testing.T) {
			admin := dbtest.User(t, s.sys, s.a.ID, principal.RoleAdmin)
			ctx, cancel := context.WithCancel(t.Context())
			var starts sync.WaitGroup
			defer func() { cancel(); starts.Wait() }()
			for i := range 4 {
				starts.Go(func() {
					time.Sleep(time.Duration(i) * 50 * time.Millisecond)
					for ctx.Err() == nil {
						assert.NoError(t, dbx.System(t.Context(), s.sys, dbx.ReasonSession, func(tx pgx.Tx) error {
							for _, step := range []func(pgx.Tx) error{
								lock("SELECT pg_advisory_xact_lock_shared(support_end_queue($1, id)) FROM users WHERE id = $2 FOR KEY SHARE", s.a.ID, admin),
								lock("SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR SHARE", s.a.ID, admin),
							} {
								if err := step(tx); err != nil {
									return err
								}
							}
							time.Sleep(200 * time.Millisecond)
							return nil
						}))
					}
				})
			}
			time.Sleep(300 * time.Millisecond)
			limit, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			require.NoError(t, run(limit, admin))
			assert.Equal(t, principal.RoleMember, roleOf(t, s.sys, s.a.ID, admin))
		})
	}
	assert.Equal(t, b, s.rows(t, s.b.ID))
}

// TestMappingLockOrder: somebody else has one lock of the person when a sign-in or a recheck
// comes, and takes the next one of the order (queue.go) while it waits: it gets it at once.
// This is so with every rule, also with one for a team only.
func TestMappingLockOrder(t *testing.T) {
	s := newCommonStand(t, 0)
	account, queue := "SELECT FROM users WHERE id = $2 AND $1::uuid IS NOT NULL FOR NO KEY UPDATE", "SELECT pg_advisory_xact_lock(support_end_queue($1, $2))"
	ops := dbtest.Team(t, s.sys, s.a.ID)
	member, team := "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", "INSERT INTO team_member (team_id, org_id, user_id) VALUES ('"+ops.String()+"', $1, $2)"
	for rule, r := range map[string]ClaimMapping{"role": adminRule, "team": {Claim: "groups", Regex: "admins", TeamID: &ops}} {
		for way, run := range mapped(s, []ClaimMapping{r}) {
			for name, c := range map[string][2]string{
				"an invitation has the account": {account, queue},
				"a removal has the queue":       {queue, member},
				"a group has the queue":         {queue, team},
			} {
				if way == "recheck" && c[0] == account {
					continue // it does not lock the account
				}
				t.Run(rule+", "+way+", "+name, func(t *testing.T) {
					user := dbtest.User(t, s.sys, s.a.ID, principal.RoleMember)
					require.NoError(t, lockedDuring(t, s.sys, func() error { return run(t.Context(), user, "admins") }, "without a deadlock",
						lock(c[0], s.a.ID, user), func(tx pgx.Tx) error {
							time.Sleep(100 * time.Millisecond)
							begin := time.Now()
							err := lock(c[1], s.a.ID, user)(tx)
							assert.Less(t, time.Since(begin), 250*time.Millisecond, "sooner than a sign-in gives up its wait")
							return err
						}))
				})
			}
		}
	}
}

// TestQueueRoles: only an admin and who becomes one are queued, by id, never an owner nor a
// temporary member; others wait for them until the transaction ends. B stays as it is.
func TestQueueRoles(t *testing.T) {
	s := newCommonStand(t, 0)
	admin, joins, stays := dbtest.User(t, s.sys, s.a.ID, principal.RoleAdmin), dbtest.User(t, s.sys, s.a.ID, principal.RoleMember), dbtest.User(t, s.sys, s.a.ID, principal.RoleMember)
	staff, request := dbtest.NewSupport(t, s.sys, s.a)
	dbtest.GrantSupport(t, s.sys, request)
	b := s.rows(t, s.b.ID)
	ref := IdPRef{OrgID: s.a.ID, Mapping: []ClaimMapping{adminRule}}
	groups := map[uuid.UUID][]string{admin: nil, joins: {"x", "admins"}, stays: {"x"}, s.a.Owner: {"admins"}, staff: {"admins"}, s.b.Member: {"admins"}}
	require.NoError(t, dbx.InOrg(t.Context(), s.app, s.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		var before, after string
		require.NoError(t, tx.QueryRow(t.Context(), "SHOW statement_timeout").Scan(&before))
		got, err := s.svc.QueueRoles(t.Context(), tx, ref, groups)
		require.NoError(t, err)
		assert.Equal(t, slices.SortedFunc(slices.Values([]uuid.UUID{admin, joins}), func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) }), got)
		require.NoError(t, tx.QueryRow(t.Context(), "SHOW statement_timeout").Scan(&after))
		assert.Equal(t, before, after)
		for user := range maps.Keys(groups) {
			var free bool
			require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT pg_try_advisory_xact_lock_shared(support_end_queue($1, $2))", s.a.ID, user).Scan(&free))
			assert.Equal(t, !slices.Contains(got, user), free)
		}
		return nil
	}))
	assert.Equal(t, b, s.rows(t, s.b.ID))
}

// TestQueueRolesById: while one of two waits for the start of the person with the higher id, it
// has the queue of the other one already.
func TestQueueRolesById(t *testing.T) {
	s := newCommonStand(t, 0)
	people := []uuid.UUID{dbtest.User(t, s.sys, s.a.ID, principal.RoleAdmin), dbtest.User(t, s.sys, s.a.ID, principal.RoleAdmin)}
	slices.SortFunc(people, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	require.NoError(t, lockedDuring(t, s.sys, func() error {
		return dbx.InOrg(t.Context(), s.app, s.a.ID, uuid.Nil, func(tx pgx.Tx) error {
			_, err := s.svc.QueueRoles(t.Context(), tx, IdPRef{OrgID: s.a.ID, Mapping: []ClaimMapping{adminRule}}, map[uuid.UUID][]string{people[0]: nil, people[1]: nil})
			return err
		})
	}, "", lock("SELECT pg_advisory_xact_lock_shared(support_end_queue($1, $2))", s.a.ID, people[1]), func(pgx.Tx) error {
		var free bool
		err := s.sys.QueryRow(t.Context(), "SELECT pg_try_advisory_xact_lock_shared(support_end_queue($1, $2))", s.a.ID, people[0]).Scan(&free)
		assert.False(t, free)
		return err
	}))
}

// TestQueueRolesGivesUp: a start of each of two admins goes on, the first one ends 2 s
// after the wait began and the second one not at all: the whole wait ends after 4 s, not
// each of them, which would be after 6 s.
func TestQueueRolesGivesUp(t *testing.T) {
	s := newCommonStand(t, 0)
	groups := map[uuid.UUID][]string{}
	for range 2 { // no more: the pool of the starts has two connections
		groups[dbtest.User(t, s.sys, s.a.ID, principal.RoleAdmin)] = nil
	}
	people := slices.SortedFunc(maps.Keys(groups), func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	var ends []func()
	for _, user := range people {
		tx, err := s.sys.Begin(t.Context())
		require.NoError(t, err)
		end := sync.OnceFunc(func() { _ = tx.Rollback(context.Background()) })
		defer end()
		require.NoError(t, lock("SELECT pg_advisory_xact_lock_shared(support_end_queue($1, $2))", s.a.ID, user)(tx))
		ends = append(ends, end)
	}
	var took time.Duration
	err := s.svc.changeMembers(t.Context(), s.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		begin := time.Now() // not before: a busy machine takes a while to open the connection
		time.AfterFunc(2*time.Second, ends[0])
		_, err := s.svc.QueueRoles(t.Context(), tx, IdPRef{OrgID: s.a.ID, Mapping: []ClaimMapping{adminRule}}, groups)
		took = time.Since(begin)
		return err
	})
	assert.True(t, apperr.IsBusy(err), err)
	assert.InDelta(t, changeLockWait.Seconds(), took.Seconds(), 1.5)
}
