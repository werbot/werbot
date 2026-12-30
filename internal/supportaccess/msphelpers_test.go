package supportaccess

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// mspStand is a stand where a is a child of parent, as second is, and staff an admin of
// parent with a second factor who is no instance admin. The rows of parent, of b and of
// its child ofB stay as they are.
type mspStand struct {
	*stand
	parent, other, ofB dbtest.Tenant // other: the second child of parent
}

func newMSPStand(t *testing.T) *mspStand {
	t.Helper()
	m := &mspStand{stand: newStand(t)}
	m.parent, m.ofB = dbtest.NewTenant(t, m.pool, "msp"), dbtest.NewChildTenant(t, m.pool, m.b.ID, "of-b")
	m.other = dbtest.NewChildTenant(t, m.pool, m.parent.ID, "c2")
	m.exec(t, "UPDATE organization SET parent_id = $2 WHERE id = $1", m.a.ID, m.parent.ID)
	m.home = m.parent.ID
	m.staff = m.newTech(t, "Tim", principal.RoleAdmin)
	m.name = "Tim (" + m.loginOf(t, m.staff) + ")"
	dbtest.Unchanged(t, m.pool, m.ofB.ID)
	return m
}

// newTech is a member of the parent with role and a second factor.
func (m *mspStand) newTech(t *testing.T, name, role string) (id uuid.UUID) {
	t.Helper()
	id = dbtest.User(t, m.pool, m.parent.ID, role)
	m.exec(t, "UPDATE users SET name = $2, email = login || '@msp.example.test' WHERE id = $1", id, name)
	m.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now())", id)
	return id
}

// setAccess is msp_access of a.
func (m *mspStand) setAccess(t *testing.T, value string) {
	t.Helper()
	m.exec(t, "UPDATE org_setting SET msp_access = $2 WHERE org_id = $1", m.a.ID, value)
}

// entry is an entry of staff to a for an hour; change alters it.
func (m *mspStand) entry(change ...func(*MSPEntry)) MSPEntry {
	e := MSPEntry{OrgID: m.a.ID, ParentID: m.parent.ID, UserID: m.staff, Reason: reason, Duration: time.Hour}
	for _, c := range change {
		c(&e)
	}
	return e
}

func entryBy(user uuid.UUID) func(*MSPEntry) { return func(e *MSPEntry) { e.UserID = user } }

// enter is an entry that passes; the name of the organization is left out, as in now.
func (m *mspStand) enter(t *testing.T, change ...func(*MSPEntry)) Request {
	t.Helper()
	r, err := m.svc.EnterMSP(t.Context(), m.entry(change...))
	require.NoError(t, err)
	r.OrgName = ""
	return r
}

// counted is how many calls the limit of requests has seen.
func (m *mspStand) counted(t *testing.T) int {
	t.Helper()
	return one[int](t, m.stand, "SELECT coalesce(sum(count), 0) FROM rate_limit")
}
