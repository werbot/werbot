package supportaccess

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// mspEvent is an event about r by actor (nil: the system) with mode and the parent.
func (m *mspStand) mspEvent(action, mode string, r Request, actor *uuid.UUID, data map[string]any) event {
	e := event{Action: action, Kind: "user", TargetType: "support_access_request", TargetID: r.ID.String(), Actor: actor, Data: map[string]any{
		"support_request_id": r.ID.String(), "mode": mode, "msp_parent_org_id": m.parent.ID.String(), "msp_parent_org_name": m.parent.Name}}
	if actor == nil {
		e.Kind = "system"
	}
	if strings.HasPrefix(action, "instance.") {
		e.Data["org_id"] = m.a.ID.String()
	} else {
		e.Data["requester_name"] = m.name
	}
	maps.Copy(e.Data, data)
	return e
}

// switches opens the organization of r for staff from the parent.
func (m *mspStand) switches(t *testing.T, r Request) error {
	t.Helper()
	p, err := m.signedIn(t.Context(), m.parent.ID)
	require.NoError(t, err)
	_, err = m.ids.SwitchOrganization(principal.With(t.Context(), p), r.OrgID, "test")
	return err
}

// toldParent checks the last event of the parent: it is about the entry r of staff, who is
// active in the parent by it and not in the child, and no support in the parent.
func (m *mspStand) toldParent(t *testing.T, r Request, mode string) {
	t.Helper()
	rows, _ := m.sys.Query(t.Context(), `SELECT action, actor_kind, target_type, target_id, actor_user_id, data FROM audit_event
		WHERE org_id = $1 AND action ~ '^(msp|support_access)' ORDER BY id DESC LIMIT 1`, m.parent.ID)
	got, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[event])
	require.NoError(t, err)
	assert.Equal(t, event{"msp.child.enter", "user", "organization", m.a.ID.String(), &m.staff, map[string]any{"child_id": m.a.ID.String(),
		"name": m.a.Name, "request_id": r.ID.String(), "mode": mode, "duration": "1h0m0s"}}, got)
	assert.Equal(t, []uuid.UUID{m.parent.ID}, one[[]uuid.UUID](t, m.stand, "SELECT array_agg(org_id) FROM usage_daily WHERE subject_id = $1", m.staff))
}

// TestEnterMSPApproval: an entry waits for an owner of the child, gives no membership
// before, and names the parent in the events, the email, the notification, the list and
// the banner. The access that the owner approves is one of an hour from then.
func TestEnterMSPApproval(t *testing.T) {
	m := newMSPStand(t)
	dbtest.Unchanged(t, m.pool, m.other.ID)
	before := m.all(t)
	inParent := dbtest.Rows(t, m.pool, m.parent.ID)
	r, err := m.svc.EnterMSP(fromClient(t.Context(), "203.0.113.7:4711"), m.entry())
	require.NoError(t, err)
	m.toldParent(t, r, "approval")
	assert.Equal(t, 3, one[int](t, m.stand, "SELECT count(*) FROM audit_event WHERE host(ip) = '203.0.113.7'"), "from where, in all three")
	inParent["audit_event"]++
	inParent["usage_daily"]++
	assert.Equal(t, inParent, dbtest.Rows(t, m.pool, m.parent.ID), "nothing else in the parent")
	assert.Equal(t, Request{ID: r.ID, OrgID: m.a.ID, RequestedBy: &m.staff, OrgName: m.a.Name, RequesterName: m.name,
		RequesterEmail: m.emailOf(t, m.staff), Reason: reason, Role: "admin", Status: "pending", Duration: time.Hour, MSPName: m.parent.Name,
		ExpiresAt: r.CreatedAt.Add(12 * time.Hour), CreatedAt: r.CreatedAt}, r)
	require.Error(t, m.switches(t, r), "no access before the approval")

	asked := map[string]any{"role": "admin", "duration": "1h0m0s", "ticket": ""}
	inOrg := []event{m.mspEvent("support_access.request", "approval", r, &m.staff, with(asked, map[string]any{"reason": reason}))}
	assert.Equal(t, inOrg, m.events(t, &m.a.ID))
	assert.Equal(t, []event{m.mspEvent("instance.support_access.request", "approval", r, &m.staff, asked)}, m.events(t, nil), "without the reason")
	mails := m.mails(t)
	require.Len(t, mails, 2, "the enabled owners")
	for _, mail := range mails {
		assert.Equal(t, "support_access_requested", mail.Template)
		assert.Equal(t, &r.ID, mail.Ref)
		assert.Equal(t, m.parent.Name, mail.Data["msp"])
	}
	subject, body, err := notify.Render(mails[0].Template, mails[0].Data)
	require.NoError(t, err)
	assert.Equal(t, "MSP "+m.parent.Name+" requests access to "+m.a.Name, subject)
	assert.NotContains(t, strings.ToLower(strings.ReplaceAll(body, "/support-access", "")), "support")
	require.Len(t, m.channels.events, 1)
	assert.Equal(t, []string{"Access requested by MSP " + m.parent.Name, m.name + " of MSP " + m.parent.Name + " requests admin access to " + m.a.Name + " for 1h. Reason: " + reason},
		[]string{m.channels.events[0].Title, m.channels.events[0].Text})
	m.noAddress(t)
	after := m.all(t)
	before.rows["support_access_request"]++
	before.rows["audit_event"]++
	assert.Equal(t, before.rows, after.rows, "nothing else in the organization")

	_, err = m.svc.Approve(t.Context(), owner(m.ofB.ID, m.ofB.Owner), r.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound, "an owner of another organization")
	_, err = m.svc.Approve(t.Context(), owner(m.parent.ID, m.parent.Owner), r.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound, "an owner of the parent")
	approved, err := m.svc.Approve(t.Context(), owner(m.a.ID, m.a.Owner), r.ID)
	require.NoError(t, err)
	assert.Equal(t, m.now(t, r.ID), approved)
	assert.Equal(t, statusActive, approved.Status)
	assert.Equal(t, &m.a.Owner, approved.DecidedBy)
	assert.False(t, approved.Standing)
	assert.Equal(t, approved.StartedAt.Add(time.Hour), approved.ExpiresAt)
	assert.Equal(t, append(inOrg, m.mspEvent("support_access.approve", "approval", r, &m.a.Owner, nil),
		m.mspEvent("support_access.start", "approval", r, nil, map[string]any{"user_id": m.staff.String(), "role": "admin",
			"expires_at": approved.ExpiresAt.UTC().Format(time.RFC3339Nano), "reason": reason})), m.events(t, &m.a.ID))
	assert.Len(t, m.mails(t), 2)
	require.NoError(t, m.switches(t, r))

	list, err := m.svc.List(t.Context(), owner(m.a.ID, m.a.Owner), false, "")
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, m.parent.Name, toProto(list[0], owner(m.a.ID, m.a.Owner)).GetMspName())
	require.NoError(t, m.system(func(tx pgx.Tx) error {
		active, err := m.svc.Active(t.Context(), tx, m.a.ID)
		assert.Equal(t, []Active{{r.ID, approved.ExpiresAt, m.name, false, m.parent.Name}}, active)
		return err
	}))
}

// TestEnterMSPStanding: the access starts at once, as an admin for the time asked. Every
// enabled owner gets one urgent email that says so and none that asks for an approval.
// The end by the person needs no approval of the next entry.
func TestEnterMSPStanding(t *testing.T) {
	m := newMSPStand(t)
	dbtest.Unchanged(t, m.pool, m.other.ID)
	m.setAccess(t, "standing")
	r, err := m.svc.EnterMSP(t.Context(), m.entry())
	require.NoError(t, err)
	assert.Equal(t, m.a.Name, r.OrgName)
	r.OrgName = ""
	assert.Equal(t, m.now(t, r.ID), r)
	assert.Equal(t, []any{statusActive, true, (*uuid.UUID)(nil)}, []any{r.Status, r.Standing, r.DecidedBy})
	assert.Equal(t, r.StartedAt.Add(time.Hour), r.ExpiresAt)
	assert.Equal(t, 1, one[int](t, m.stand, `SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND role = 'admin'
		AND expires_at = $3 AND support_request_id = $4 AND disabled_at IS NULL`, m.a.ID, m.staff, r.ExpiresAt, r.ID))
	require.NoError(t, m.switches(t, r))
	m.toldParent(t, r, "standing")

	asked := map[string]any{"role": "admin", "duration": "1h0m0s", "ticket": ""}
	assert.Equal(t, []event{m.mspEvent("support_access.request", "standing", r, &m.staff, with(asked, map[string]any{"reason": reason})),
		m.mspEvent("support_access.start", "standing", r, nil, map[string]any{"user_id": m.staff.String(), "role": "admin",
			"expires_at": r.ExpiresAt.UTC().Format(time.RFC3339Nano), "reason": reason})}, m.events(t, &m.a.ID))
	assert.Equal(t, []event{m.mspEvent("instance.support_access.request", "standing", r, &m.staff, asked)}, m.events(t, nil))
	mails := m.mails(t)
	require.Len(t, mails, 2)
	assert.ElementsMatch(t, []string{m.emailOf(t, m.a.Owner), m.emailOf(t, m.second)}, []string{mails[0].To, mails[1].To})
	for _, mail := range mails {
		assert.Equal(t, "msp_access_started", mail.Template)
		assert.Equal(t, &r.ID, mail.Ref)
		subject, body, err := notify.Render(mail.Template, mail.Data)
		require.NoError(t, err)
		assert.Equal(t, "MSP "+m.parent.Name+" started access to "+m.a.Name, subject)
		for _, s := range []string{m.name, reason, r.ExpiresAt.UTC().Format(time.RFC3339), "/settings/support-access?id=" + r.ID.String()} {
			assert.Contains(t, body, s)
		}
	}
	assert.Equal(t, []string{"Access by MSP " + m.parent.Name + " started", m.name + " of MSP " + m.parent.Name + " started admin access to " + m.a.Name + " until " +
		r.ExpiresAt.UTC().Format(time.RFC3339) + ". Reason: " + reason}, []string{m.channels.events[0].Title, m.channels.events[0].Text})
	m.noAddress(t)

	ended, err := m.svc.End(t.Context(), principal.Principal{UserID: m.staff, OrgID: m.parent.ID, Role: principal.RoleAdmin}, r.ID)
	require.NoError(t, err)
	assert.True(t, ended.Standing)
	assert.Zero(t, m.members(t, r))
	assert.Equal(t, []string{"instance.support_access.request", "instance.support_access.end"}, actions(m.events(t, nil)))
	inOrg := m.events(t, &m.a.ID)
	assert.Equal(t, m.mspEvent("support_access.end", "standing", r, &m.staff, map[string]any{"reason": "ended"}), inOrg[len(inOrg)-1])

	again := m.enter(t)
	assert.Equal(t, statusActive, again.Status, "after an own end")
	m.timeUp(t, again)
	require.NoError(t, m.svc.Expire(t.Context()))
	assert.Equal(t, statusEnded, m.now(t, again.ID).Status)
	assert.Zero(t, m.members(t, again))
	assert.Equal(t, statusActive, m.enter(t).Status, "after its time")
}

// TestEnterMSPNoChild: an organization that is no child of the parent answers as one that
// does not exist, whatever its state, and nothing is counted or written.
func TestEnterMSPNoChild(t *testing.T) {
	m := newMSPStand(t)
	dbtest.Unchanged(t, m.pool, m.other.ID)
	m.exec(t, "UPDATE org_setting SET msp_access = 'standing'")
	deleted := dbtest.NewChildTenant(t, m.pool, m.b.ID, "gone")
	m.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() WHERE id = $1", deleted.ID)
	before, inParent := m.all(t), dbtest.Rows(t, m.pool, m.parent.ID)
	for name, change := range map[string]func(*MSPEntry){
		"no organization":           func(e *MSPEntry) { e.OrgID = uuid.New() },
		"a child of B":              func(e *MSPEntry) { e.OrgID = m.ofB.ID },
		"a deleted child of B":      func(e *MSPEntry) { e.OrgID = deleted.ID },
		"B":                         func(e *MSPEntry) { e.OrgID = m.b.ID },
		"the parent":                func(e *MSPEntry) { e.OrgID = m.parent.ID },
		"the child of another one":  func(e *MSPEntry) { e.ParentID = m.b.ID },
		"from the child to another": func(e *MSPEntry) { e.OrgID, e.ParentID = m.other.ID, m.a.ID },
		"from the child to parent":  func(e *MSPEntry) { e.OrgID, e.ParentID = m.parent.ID, m.a.ID },
		"no parent":                 func(e *MSPEntry) { e.OrgID, e.ParentID = m.b.ID, uuid.Nil },
	} {
		_, err := m.svc.EnterMSP(t.Context(), m.entry(change))
		require.ErrorIs(t, err, apperr.ErrNotFound, name)
		assert.EqualError(t, err, "organization not found: not found", name)
		assert.Equal(t, before, m.all(t), name)
	}
	assert.Zero(t, m.counted(t))
	assert.Equal(t, inParent, dbtest.Rows(t, m.pool, m.parent.ID))
	assert.Equal(t, statusActive, m.enter(t).Status, "control")
	assert.Equal(t, 1, m.counted(t))
}

// TestEnterMSPNeedsRole: only an enabled owner or admin of the parent by a membership of
// their own enters: no member, nobody whose membership is disabled, no support that works
// in the parent, no owner of B and no instance admin.
func TestEnterMSPNeedsRole(t *testing.T) {
	m := newMSPStand(t)
	m.setAccess(t, "standing")
	disabled, support := m.newTech(t, "Dora", principal.RoleOwner), m.newStaff(t, "Sue")
	m.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", disabled)
	visitor, request := dbtest.NewSupport(t, m.pool, m.parent)
	dbtest.GrantSupport(t, m.pool, request)
	m.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner')", dbtest.Org(t, m.pool), visitor)
	m.exec(t, "UPDATE membership SET role = 'member' WHERE user_id = $1", support)
	before := m.all(t)
	for name, user := range map[string]uuid.UUID{"a member": m.newTech(t, "Mia", principal.RoleMember), "disabled": disabled, "support in the parent": visitor,
		"an owner of B": m.b.Owner, "an instance admin who is a member": support, "nobody": uuid.New()} {
		_, err := m.svc.EnterMSP(t.Context(), m.entry(entryBy(user)))
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
		assert.EqualError(t, err, "owner or admin role in the parent organization required: permission denied", name)
		assert.Equal(t, before, m.all(t), name)
	}
	assert.Zero(t, m.counted(t))
	assert.Equal(t, statusActive, m.enter(t, entryBy(m.newTech(t, "Olga", principal.RoleOwner))).Status, "control: an owner")
	assert.Equal(t, statusActive, m.enter(t).Status, "control: an admin")
}

// TestEnterMSPRefusals: what refuses support of the installation refuses an MSP in both
// modes, and leaves nothing behind.
func TestEnterMSPRefusals(t *testing.T) {
	for _, mode := range []string{"approval", "standing"} {
		m := newMSPStand(t)
		m.setAccess(t, mode)
		noFactor, away, inside := m.newTech(t, "Nora", principal.RoleAdmin), m.newTech(t, "Abe", principal.RoleAdmin), m.newTech(t, "Ina", principal.RoleOwner)
		m.exec(t, "DELETE FROM totp_secret WHERE user_id = $1", noFactor)
		m.exec(t, "INSERT INTO membership (org_id, user_id, role, disabled_at, disabled_reason) VALUES ($1, $2, 'member', now(), 'scim')", m.other.ID, away)
		m.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", m.a.ID, inside)
		for name, c := range map[string]struct {
			change func(*MSPEntry)
			want   string
		}{
			"short reason":          {func(e *MSPEntry) { e.Reason = "123456789" }, "reason must have 10 to 1000 characters: invalid argument"},
			"invisible reason":      {func(e *MSPEntry) { e.Reason = strings.Repeat("\u200b", 10) }, "reason must be text without control or invisible characters: invalid argument"},
			"too short":             {func(e *MSPEntry) { e.Duration = 14 * time.Minute }, "duration must be from 15m to 4h: invalid argument"},
			"too long":              {func(e *MSPEntry) { e.Duration = 4*time.Hour + time.Minute }, "duration must be from 15m to 4h: invalid argument"},
			"no factor":             {entryBy(noFactor), ErrNoMFAFactor.Error()},
			"disabled elsewhere":    {entryBy(away), ErrNoOwnOrg.Error()},
			"a member of the child": {entryBy(inside), ErrAlreadyMember.Error()},
		} {
			before, counted := m.all(t), m.counted(t)
			_, err := m.svc.EnterMSP(t.Context(), m.entry(c.change))
			assert.EqualError(t, err, c.want, "%s: %s", mode, name)
			if errors.Is(err, apperr.ErrInvalidArgument) {
				assert.Equal(t, counted, m.counted(t), "%s: %s is not counted", mode, name)
			}
			assert.Equal(t, before, m.all(t), "%s: %s", mode, name)
		}
		for set, want := range map[string]error{
			"state = 'pending_deletion', purge_after = now(), purge_started_at = NULL":  orgstate.ErrPendingDeletion,
			"state = 'pending_deletion', purge_after = now(), purge_started_at = now()": orgstate.ErrPurging,
		} {
			m.exec(t, "UPDATE organization SET "+set+" WHERE id = $1", m.a.ID)
			before := m.all(t)
			_, err := m.svc.EnterMSP(t.Context(), m.entry(entryBy(m.newTech(t, "Olga", principal.RoleOwner))))
			require.ErrorIs(t, err, want, mode)
			assert.Equal(t, before, m.all(t), mode)
		}
		m.exec(t, "UPDATE organization SET state = 'suspended', purge_after = NULL, purge_started_at = NULL WHERE id = $1", m.a.ID)
		m.exec(t, "DELETE FROM rate_limit")
		r := m.enter(t)
		assert.Equal(t, mode == "standing", r.Status == statusActive, "a suspended organization lets in")
		before := m.all(t)
		_, err := m.svc.EnterMSP(t.Context(), m.entry())
		require.ErrorIs(t, err, ErrOpenRequest)
		assert.Equal(t, before, m.all(t), mode)
	}
}
