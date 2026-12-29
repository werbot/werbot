package supportaccess

import (
	"context"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// operator is an instance admin at home, whom no block of the parent signs out.
func (m *mspStand) operator(t *testing.T) principal.Principal {
	t.Helper()
	home, id := m.customer(t)
	m.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", id)
	return principal.Principal{UserID: id, OrgID: home, InstanceAdmin: true}
}

func to(org uuid.UUID) func(*MSPEntry) { return func(e *MSPEntry) { e.OrgID = org } }

// openEntries is how many requests of the parent of a wait or go on, and how many
// memberships they give.
func (m *mspStand) openEntries(t *testing.T) (requests, members int) {
	t.Helper()
	requests = one[int](t, m.stand, `SELECT count(*) FROM support_access_request WHERE msp_name <> '' AND status IN ('pending', 'active')
		AND org_id IN (SELECT id FROM organization WHERE parent_id = $1)`, m.parent.ID)
	members = one[int](t, m.stand, `SELECT count(*) FROM membership m JOIN support_access_request r ON r.id = m.support_request_id
		WHERE r.msp_name <> '' AND m.org_id IN (SELECT id FROM organization WHERE parent_id = $1)`, m.parent.ID)
	return requests, members
}

// TestBlockedParentLeavesChildren: with the block of a parent its entry into a child ends,
// with the live session, and the request that waits expires, so that no owner approves it.
// Both journals say why. Support of the installation in the child goes on, and so does the
// entry of another parent. Suspended, the parent keeps its entries. Unblocked, it gets
// none back and can ask again.
func TestBlockedParentLeavesChildren(t *testing.T) {
	m := newMSPStand(t)
	admin, life := m.operator(t), m.lifecycle(m.ids.RevokeOrgSessions)
	msp2 := dbtest.NewTenant(t, m.pool, "msp2")
	of2 := dbtest.NewChildTenant(t, m.pool, msp2.ID, "of-2")
	m.exec(t, "UPDATE org_setting SET msp_access = 'standing' WHERE org_id = ANY ($1)", []uuid.UUID{m.other.ID, of2.ID})
	tech2 := dbtest.User(t, m.pool, msp2.ID, principal.RoleAdmin)
	m.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", tech2)

	waits, runs := m.enter(t), m.enter(t, to(m.other.ID))
	entry2 := m.enter(t, entryBy(tech2), func(e *MSPEntry) { e.OrgID, e.ParentID = of2.ID, msp2.ID })
	support := m.active(t, by(m.newStaff(t, "Mia")))
	require.Equal(t, []string{statusPending, statusActive, statusActive, statusActive}, []string{waits.Status, runs.Status, entry2.Status, support.Status})
	live, live2, liveOfMember := m.live(t, m.other.ID, m.staff), m.live(t, of2.ID, tech2), m.live(t, m.other.ID, m.other.Member)

	require.NoError(t, life.Suspend(t.Context(), admin, m.parent.ID))
	requests, members := m.openEntries(t)
	require.Equal(t, [2]int{2, 1}, [2]int{requests, members}, "control: suspended")
	inChild, inOther, inInstance := len(m.events(t, &m.a.ID)), len(m.events(t, &m.other.ID)), len(m.events(t, nil))

	require.NoError(t, life.Block(t.Context(), admin, m.parent.ID))
	requests, members = m.openEntries(t)
	assert.Equal(t, [2]int{}, [2]int{requests, members})
	assert.Equal(t, "expired", m.now(t, waits.ID).Status)
	assert.Equal(t, "ended", m.now(t, runs.ID).Status)
	assert.Equal(t, "support_access", m.asked(t, live))
	assert.Empty(t, m.asked(t, liveOfMember))
	for org, want := range map[*uuid.UUID]struct {
		from   int
		action string
	}{&m.a.ID: {inChild, "support_access.expire"}, &m.other.ID: {inOther, "support_access.end"}} {
		events := m.events(t, org)[want.from:]
		require.Len(t, events, 1)
		assert.Equal(t, want.action, events[0].Action)
		assert.Equal(t, "system", events[0].Kind)
		assert.Equal(t, "msp_blocked", events[0].Data["reason"])
	}
	var told []string
	for _, e := range m.events(t, nil)[inInstance:] {
		told = append(told, e.Action)
	}
	assert.ElementsMatch(t, []string{"instance.support_access.expire", "instance.support_access.end"}, told)
	_, err := m.svc.Approve(t.Context(), owner(m.a.ID, m.a.Owner), waits.ID)
	require.ErrorIs(t, err, ErrNoOwnOrg)

	assert.Equal(t, entry2, m.now(t, entry2.ID), "the other parent")
	assert.Empty(t, m.asked(t, live2))
	assert.Equal(t, support, m.now(t, support.ID), "support of the installation")
	assert.Equal(t, 1, m.members(t, support))

	before := m.all(t)
	_, err = m.svc.EnterMSP(t.Context(), m.entry())
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNoOwnOrg, "the parent is the only organization of the person")
	second, _ := m.customer(t)
	m.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", second, m.staff)
	_, err = m.svc.EnterMSP(t.Context(), m.entry())
	require.EqualError(t, err, "organization blocked: failed precondition")
	assert.Equal(t, before.rows["support_access_request"], m.all(t).rows["support_access_request"])

	require.NoError(t, life.Resume(t.Context(), admin, m.parent.ID))
	requests, members = m.openEntries(t)
	assert.Equal(t, [2]int{}, [2]int{requests, members}, "nothing comes back")
	_, err = m.svc.Approve(t.Context(), owner(m.a.ID, m.a.Owner), waits.ID)
	require.ErrorIs(t, err, ErrNotPending)
	assert.Equal(t, statusPending, m.enter(t).Status)
	assert.Equal(t, statusActive, m.enter(t, to(m.other.ID)).Status)
}

// TestBlockedHomeSupportsNobody: a person whose only organization is blocked starts no
// support access, as with one that is being deleted; with a suspended one it does.
func TestBlockedHomeSupportsNobody(t *testing.T) {
	s := newHomeStand(t)
	life := s.lifecycle(s.ids.RevokeOrgSessions)
	require.NoError(t, life.Block(t.Context(), s.mia, s.home))
	_, err := s.create(s.ask())
	require.ErrorIs(t, err, ErrNoOwnOrg)
	require.NoError(t, life.Suspend(t.Context(), s.mia, s.home))
	_, err = s.create(s.ask())
	require.NoError(t, err)
}

// TestBlockMeetsEntry: an entry and an approval that meet the block of the parent. Who comes
// first is done first: the block ends what has started, and what comes after it is refused.
func TestBlockMeetsEntry(t *testing.T) {
	for _, op := range []string{"entry", "approval"} {
		for _, first := range []string{op, "block"} {
			t.Run(op+", "+first+" first", func(t *testing.T) {
				m := newMSPStand(t)
				admin, life := m.operator(t), m.lifecycle(m.ids.RevokeOrgSessions)
				home, _ := m.customer(t) // so that the block of the parent alone refuses
				m.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", home, m.staff)
				block := func() error { return life.Block(context.Background(), admin, m.parent.ID) }
				access := func() error { _, err := m.svc.EnterMSP(context.Background(), m.entry()); return err }
				gate, id, late := "SELECT FROM org_setting WHERE org_id = $1 FOR UPDATE", m.a.ID, orgstate.ErrBlocked
				if op == "approval" {
					r := m.enter(t)
					access = func() error {
						_, err := m.svc.Approve(context.Background(), owner(m.a.ID, m.a.Owner), r.ID)
						return err
					}
					gate, id, late = "SELECT FROM support_access_request WHERE id = $1 FOR UPDATE", r.ID, ErrNotPending
				} else {
					m.setAccess(t, "standing")
				}
				if first == "block" {
					// The sign-out comes after the lock of the parent and the end of the entries.
					m.exec(t, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at, idp_bound)
						VALUES (uuid_send(gen_random_uuid()), $1, $2, now() + interval '1 hour', false)`, m.parent.Member, m.parent.ID)
					firstErr, secondErr := dbtest.InOrder(t, m.sys, block, access, "SELECT FROM user_session WHERE org_id = $1 FOR UPDATE", m.parent.ID)
					require.NoError(t, firstErr)
					require.ErrorIs(t, secondErr, late)
				} else {
					firstErr, secondErr := dbtest.InOrder(t, m.sys, access, block, gate, id)
					require.NoError(t, firstErr)
					require.NoError(t, secondErr)
					assert.Equal(t, "ended", one[string](t, m.stand, "SELECT status FROM support_access_request"), "control: it had started")
				}
				requests, members := m.openEntries(t)
				assert.Equal(t, [2]int{}, [2]int{requests, members})
			})
		}
	}
}

// TestSuspendedParentEnters: only a block of the parent refuses an entry here. The gate
// refuses the person of a suspended one before, unless the request has waited since.
func TestSuspendedParentEnters(t *testing.T) {
	m := newMSPStand(t)
	require.NoError(t, m.lifecycle(m.ids.RevokeOrgSessions).Suspend(t.Context(), m.operator(t), m.parent.ID))
	assert.Equal(t, statusPending, m.enter(t).Status)
}

// TestBlockWithBusyRequester: an entry whose person came after LockEntrants and is held by
// somebody else is not left open: the block is refused.
func TestBlockWithBusyRequester(t *testing.T) {
	m := newMSPStand(t)
	r := m.enter(t)
	block := func() error {
		return m.system(func(tx pgx.Tx) error { _, err := m.svc.OrgBlocked(t.Context(), tx, m.parent.ID); return err })
	}
	release := m.hold(t, "SELECT FROM users WHERE $1::uuid IS NOT NULL AND id = $2 FOR UPDATE", m.parent.ID)
	require.ErrorIs(t, block(), errRequesterBusy)
	assert.Equal(t, statusPending, m.now(t, r.ID).Status)
	release()
	require.NoError(t, block())
	assert.Equal(t, "expired", m.now(t, r.ID).Status)
}

// TestBlockMeetsEntriesWithoutDeadlock: two admins of the parent enter a child, an owner
// approves and revokes, and the job runs while the parent is blocked, many times. Nothing
// is open when the block is done, no call finds a deadlock, and each block succeeds or says
// to try again.
func TestBlockMeetsEntriesWithoutDeadlock(t *testing.T) {
	m := newMSPStand(t)
	m.svc.cfg.Channels = nil // the one of the stand is for one call at a time
	admin, life := m.operator(t), m.lifecycle(m.ids.RevokeOrgSessions)
	deadlocks := func() int64 {
		return one[int64](t, m.stand, "SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()")
	}
	before, started := deadlocks(), 0
	for range 40 {
		open, _ := m.newChild(t, "standing")
		asked, decides := m.newChild(t, "approval")
		runs, revokes := m.newChild(t, "standing")
		kim, lee := m.newTech(t, "Kim", principal.RoleAdmin), m.newTech(t, "Lee", principal.RoleAdmin)
		waits, running := m.enter(t, entryBy(kim), to(asked)), m.enter(t, entryBy(lee), to(runs))
		ops := []func(ctx context.Context) error{
			func(ctx context.Context) error {
				_, err := m.svc.EnterMSP(ctx, m.entry(entryBy(kim), to(open)))
				return err
			},
			func(ctx context.Context) error {
				_, err := m.svc.EnterMSP(ctx, m.entry(entryBy(lee), to(open)))
				return err
			},
			func(ctx context.Context) error {
				_, err := m.svc.Approve(ctx, owner(asked, decides), waits.ID)
				return err
			},
			func(ctx context.Context) error {
				_, err := m.svc.Revoke(ctx, owner(runs, revokes), running.ID)
				return err
			},
			m.svc.Expire,
		}
		done := make(chan error, len(ops))
		for _, op := range ops {
			delay := rand.N(10 * time.Millisecond) //nolint:gosec // only spreads them
			go func() {
				time.Sleep(delay)
				done <- op(context.Background())
			}()
		}
		for err := apperr.ErrUnavailable; err != nil; {
			err = life.Block(context.Background(), admin, m.parent.ID)
			if err != nil {
				require.ErrorIs(t, err, apperr.ErrUnavailable)
			}
		}
		for range ops {
			if err := <-done; err == nil {
				started++
			}
		}
		requests, members := m.openEntries(t)
		require.Equal(t, [2]int{}, [2]int{requests, members})
		require.NoError(t, life.Resume(context.Background(), admin, m.parent.ID))
	}
	assert.Greater(t, started, 40, "control: more than the job goes through")
	time.Sleep(1500 * time.Millisecond) // a connection reports its deadlocks once a second
	assert.Equal(t, before, deadlocks())
}
