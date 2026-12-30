package supportaccess

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// newChild is a new child of the parent with msp_access and an owner.
func (m *mspStand) newChild(t *testing.T, access string) (org, boss uuid.UUID) {
	t.Helper()
	org, boss = m.customer(t)
	m.exec(t, "UPDATE organization SET parent_id = $2 WHERE id = $1", org, m.parent.ID)
	m.exec(t, "UPDATE org_setting SET msp_access = $2 WHERE org_id = $1", org, access)
	return org, boss
}

// TestRolesMeetMSPWithoutDeadlock: two admins of the parent, who are admins of another
// organization too, lose that role and get it back in both, by a sign-in, a group and by
// hand, while they enter children with and without an approval, an owner approves a request
// or revokes an access, another one changes the settings, and the job ends an entry whose
// time is over. When all is done nobody has an access without the role.
func TestRolesMeetMSPWithoutDeadlock(t *testing.T) {
	m := newMSPStand(t)
	m.svc.cfg.Channels = nil // the one of the stand is for one call at a time
	second, chief := m.customer(t)
	homes := map[uuid.UUID]uuid.UUID{m.parent.ID: m.parent.Owner, second: chief}
	counts := map[string]*atomic.Int64{"approve": {}, "enter": {}, "ask": {}, "revoke": {}}
	m.meetRoles(t, 60, func(t *testing.T) roleRound {
		r := roleRound{homes: homes, ops: map[string]func(context.Context) error{"expire": m.svc.Expire, "expire on another server": m.svc.Expire}}
		open, opener := m.newChild(t, "standing")
		closed, _ := m.newChild(t, "approval")
		asked, decides := m.newChild(t, "approval")
		over, _ := m.newChild(t, "standing")
		runs, revokes := m.newChild(t, "standing")
		r.ops["settings"] = func(ctx context.Context) error {
			_, err := m.ids.UpdateSettings(ctx, owner(open, opener), identity.OrgSettings{MaskOutput: "all"}, []string{"mask_output"})
			return err
		}
		counted := func(op, name string, do func(context.Context) error) {
			r.ops[op+" "+name] = func(ctx context.Context) error {
				err := do(ctx)
				if err == nil {
					counts[op].Add(1)
				}
				return err
			}
		}
		for _, name := range []string{"Kim", "Lee"} {
			id := m.newTech(t, name, principal.RoleAdmin)
			r.people = append(r.people, id)
			m.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'admin')", second, id)
			to := func(org uuid.UUID) MSPEntry {
				return m.entry(entryBy(id), func(e *MSPEntry) { e.OrgID = org })
			}
			before := func(org uuid.UUID) Request {
				out, err := m.svc.EnterMSP(t.Context(), to(org))
				require.NoError(t, err)
				return out
			}
			m.timeUp(t, before(over))
			waits, running := before(asked), before(runs)
			counted("enter", name, func(ctx context.Context) error { _, err := m.svc.EnterMSP(ctx, to(open)); return err })
			counted("ask", name, func(ctx context.Context) error { _, err := m.svc.EnterMSP(ctx, to(closed)); return err })
			counted("approve", name, func(ctx context.Context) error {
				_, err := m.svc.Approve(ctx, owner(asked, decides), waits.ID)
				return err
			})
			counted("revoke", name, func(ctx context.Context) error {
				_, err := m.svc.Revoke(ctx, owner(runs, revokes), running.ID)
				return err
			})
			r.ops["enter again "+name] = func(ctx context.Context) error { _, err := m.svc.EnterMSP(ctx, to(over)); return err }
		}
		return r
	})
	for op, n := range counts {
		assert.Positive(t, n.Load(), "control: %s", op)
	}
	assert.Zero(t, one[int](t, m.stand, `SELECT count(*) FROM membership s JOIN organization o ON o.id = s.org_id
		JOIN membership h ON h.org_id = o.parent_id AND h.user_id = s.user_id
		WHERE s.support_request_id IS NOT NULL AND s.disabled_at IS NULL AND s.expires_at > now() AND h.role = 'member'`), "an access without the role")
}

// TestRoleMeetsMSPEntry: an entry or an approval that meets the loss of the role in the
// parent ends with the role when it came first, and is refused when it comes second.
func TestRoleMeetsMSPEntry(t *testing.T) {
	for way, change := range roleWays {
		for _, op := range []string{"entry", "approval"} {
			for _, first := range []string{op, "role"} {
				t.Run(way+", "+op+", "+first+" first", func(t *testing.T) {
					m := newMSPStand(t)
					var r Request
					access := func() (err error) { r, err = m.svc.EnterMSP(context.Background(), m.entry()); return err }
					refusal := "owner or admin role in the parent organization required: permission denied"
					if op == "approval" {
						r = m.enter(t)
						access = func() error {
							_, err := m.svc.Approve(context.Background(), owner(m.a.ID, m.a.Owner), r.ID)
							return err
						}
						refusal = ErrNotParentAdmin.Error()
					} else {
						m.setAccess(t, "standing")
					}
					role := func() error {
						return change(context.Background(), m.stand, m.parent.ID, m.parent.Owner, principal.RoleMember, []uuid.UUID{m.staff})
					}
					if first == "role" {
						firstErr, secondErr := dbtest.InOrder(t, m.sys, role, access, "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", m.parent.ID, m.staff)
						require.NoError(t, firstErr)
						require.EqualError(t, secondErr, refusal)
						assert.Zero(t, one[int](t, m.stand, "SELECT count(*) FROM membership WHERE support_request_id IS NOT NULL"))
						return
					}
					// The setting comes after the memberships at an entry; an approval ends at its request.
					gate, id := "SELECT FROM org_setting WHERE org_id = $1 FOR UPDATE", m.a.ID
					if op == "approval" {
						gate, id = "SELECT FROM support_access_request WHERE id = $1 FOR UPDATE", r.ID
					}
					firstErr, secondErr := dbtest.InOrder(t, m.sys, access, role, gate, id)
					require.NoError(t, firstErr)
					require.NoError(t, secondErr)
					assert.Equal(t, "requester_not_admin", dbtest.SupportState(t, m.pool, r.ID))
				})
			}
		}
	}
}

// TestMSPRevokeMeetsEntry: while an owner revokes the access of one admin another one
// enters. When the revocation is there first, the entry needs an approval.
func TestMSPRevokeMeetsEntry(t *testing.T) {
	m := newMSPStand(t)
	m.setAccess(t, "standing")
	olga := m.newTech(t, "Olga", principal.RoleOwner)
	r := m.enter(t)
	// The clean-up of the revocation waits for the account, so the request stays active.
	tx, err := m.sys.Begin(t.Context())
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck // done on success
	_, err = tx.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR UPDATE", m.staff)
	require.NoError(t, err)
	revoked := m.started(t, func() error {
		_, err := m.svc.Revoke(context.Background(), owner(m.a.ID, m.a.Owner), r.ID)
		return err
	})
	require.Eventually(t, func() bool { return m.letIn(t, r) == 0 }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, statusActive, m.now(t, r.ID).Status, "control: not closed yet")
	assert.Equal(t, statusPending, m.enter(t, entryBy(olga)).Status)
	require.NoError(t, tx.Commit(t.Context()))
	require.NoError(t, <-revoked)
	assert.Equal(t, statusRevoked, m.now(t, r.ID).Status)
}

// TestMSPDenialMeetsEntry: an entry that waits for the denial of another one goes by it.
func TestMSPDenialMeetsEntry(t *testing.T) {
	m := newMSPStand(t)
	waits := m.enter(t)
	m.setAccess(t, "standing")
	olga := m.newTech(t, "Olga", principal.RoleOwner)
	server := New(m.svc.cfg) // another one: in one server the entry waits for its place
	var r Request
	denied, entered := dbtest.InOrder(t, m.sys, func() error {
		_, err := m.svc.Deny(context.Background(), owner(m.a.ID, m.a.Owner), waits.ID)
		return err
	}, func() (err error) {
		r, err = server.EnterMSP(context.Background(), m.entry(entryBy(olga)))
		return err
	}, "SELECT FROM support_access_request WHERE id = $1 FOR UPDATE", waits.ID)
	require.NoError(t, denied)
	require.NoError(t, entered)
	assert.Equal(t, statusPending, r.Status)
}
