package supportaccess

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestCreateRequest: a request waits twelve hours for an owner, gives no membership,
// and tells the enabled owners, the channels and both audit logs.
func TestCreateRequest(t *testing.T) {
	s := newStand(t)
	before := s.all(t)
	r, err := s.svc.RequestAccess(fromClient(s.as(s.staff), "203.0.113.7:4711"), s.ask(by(uuid.New())))
	require.NoError(t, err)

	assert.Equal(t, Request{ID: r.ID, OrgID: s.a.ID, RequestedBy: &s.staff, OrgName: s.a.Name, RequesterName: s.name,
		RequesterEmail: s.emailOf(t, s.staff), Reason: reason, Ticket: "SUP-42", Role: "admin", Status: "pending", Duration: time.Hour,
		ExpiresAt: r.CreatedAt.Add(12 * time.Hour), CreatedAt: r.CreatedAt}, r, "the caller is the requester, whoever was named")
	assert.WithinDuration(t, time.Now(), r.CreatedAt, time.Minute)
	assert.Zero(t, one[int](t, s, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2", s.a.ID, s.staff))

	want := map[string]any{"support_request_id": r.ID.String(), "role": "admin", "duration": "1h0m0s", "ticket": "SUP-42"}
	target := event{Kind: "user", TargetType: "support_access_request", TargetID: r.ID.String(), Actor: &s.staff}
	inOrg, inInstance := target, target
	inOrg.Action, inOrg.Data = "support_access.request", with(want, map[string]any{"requester_name": s.name, "reason": reason})
	inInstance.Action, inInstance.Data = "instance.support_access.request", with(want, map[string]any{"org_id": s.a.ID.String()})
	assert.Equal(t, []event{inOrg}, s.events(t, &s.a.ID))
	assert.Equal(t, []event{inInstance}, s.events(t, nil), "without the reason")
	assert.Equal(t, 2, one[int](t, s, "SELECT count(*) FROM audit_event WHERE host(ip) = '203.0.113.7'"), "from where, in both")
	assert.Zero(t, one[int](t, s, "SELECT count(*) FROM usage_daily WHERE subject_id = $1", s.staff))

	url := "https://w.example.test/settings/support-access?id=" + r.ID.String()
	data := map[string]string{"org": s.a.Name, "requester": s.name, "reason": reason, "ticket": "SUP-42", "role": "admin", "duration": "1h",
		"expires_at": r.ExpiresAt.UTC().Format(time.RFC3339), "url": url}
	assert.ElementsMatch(t, []mail{{s.emailOf(t, s.a.Owner), "support_access_requested", &r.ID, data},
		{s.emailOf(t, s.second), "support_access_requested", &r.ID, data}}, s.mails(t), "the enabled owners")
	require.Len(t, s.channels.events, 1)
	ev := s.channels.events[0]
	assert.ElementsMatch(t, []uuid.UUID{s.a.Owner, s.second}, ev.Recipients)
	ev.Recipients = nil
	assert.Equal(t, ChannelEvent{Kind: "support_access", OrgID: s.a.ID, Title: "Support access requested",
		Text: s.name + " requests admin access to " + s.a.Name + " for 1h. Ticket: SUP-42. Reason: " + reason, URL: url}, ev)
	s.noAddress(t)

	after := s.all(t)
	before.rows["support_access_request"]++
	before.rows["audit_event"]++
	assert.Equal(t, before.rows, after.rows, "nothing else in the organization")
}

// fromClient is ctx as a request from addr carries it (clientip.Middleware).
func fromClient(ctx context.Context, addr string) (out context.Context) {
	r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
	r.RemoteAddr = addr
	clientip.Middleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { out = r.Context() })).
		ServeHTTP(httptest.NewRecorder(), r)
	return out
}

// with is m and more in one map.
func with(m, more map[string]any) map[string]any {
	out := maps.Clone(m)
	maps.Copy(out, more)
	return out
}

// TestCreateRequestValidates: each refusal leaves nothing behind, and the same request
// passes with a valid value at the edge.
func TestCreateRequestValidates(t *testing.T) {
	s := newStand(t)
	noFactor, unconfirmed := s.newStaff(t, "Nora"), s.newStaff(t, "Uma")
	s.exec(t, "DELETE FROM totp_secret WHERE user_id = $1", noFactor)
	s.exec(t, "UPDATE totp_secret SET confirmed_at = NULL WHERE user_id = $1", unconfirmed)
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", s.a.Member)
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.home, s.a.Member)
	away := s.newStaff(t, "Abe")
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", away)
	set := func(f func(*NewRequest)) NewRequest { return s.ask(f) }
	invalid := apperr.ErrInvalidArgument
	for name, tc := range map[string]struct {
		in   NewRequest
		want error
		text string
	}{
		"short reason":       {set(func(in *NewRequest) { in.Reason = "123456789" }), invalid, "reason must have 10 to 1000 characters"},
		"blank reason":       {set(func(in *NewRequest) { in.Reason = "x" + strings.Repeat(" ", 20) }), invalid, "reason must have"},
		"long reason":        {set(func(in *NewRequest) { in.Reason = strings.Repeat("ж", 1001) }), invalid, "reason must have"},
		"reason with NUL":    {set(func(in *NewRequest) { in.Reason = reason + "\x00" }), invalid, "reason must be text"},
		"reason not UTF-8":   {set(func(in *NewRequest) { in.Reason = reason + "\xff" }), invalid, "reason must be text"},
		"invisible reason":   {set(func(in *NewRequest) { in.Reason = strings.Repeat("\u200b", 10) }), invalid, "reason must be text"},
		"long ticket":        {set(func(in *NewRequest) { in.Ticket = strings.Repeat("x", 257) }), invalid, "ticket must have at most 256"},
		"invisible ticket":   {set(func(in *NewRequest) { in.Ticket = "\u2060" }), invalid, "ticket must be text"},
		"ticket with escape": {set(func(in *NewRequest) { in.Ticket = "\x1b[2J1" }), invalid, "ticket must be text"},
		"owner":              {set(func(in *NewRequest) { in.Role = principal.RoleOwner }), invalid, "role must be admin or member"},
		"no role":            {set(func(in *NewRequest) { in.Role = "" }), invalid, "role must be"},
		"too short":          {set(func(in *NewRequest) { in.Duration = 14 * time.Minute }), invalid, "duration must be from 15m to 4h"},
		"too long":           {set(func(in *NewRequest) { in.Duration = 4*time.Hour + time.Minute }), invalid, "duration must be from"},
		"long emergency":     {set(func(in *NewRequest) { in.Emergency, in.Duration = true, 61*time.Minute }), invalid, "must be at most 1h"},
		"no organization":    {set(func(in *NewRequest) { in.OrgID = uuid.New() }), apperr.ErrNotFound, "organization not found"},
		"no account":         {set(by(uuid.New())), apperr.ErrNotFound, "user not found"},
		"member":             {set(by(s.a.Admin)), ErrAlreadyMember, "already a member of the organization: failed precondition"},
		"disabled member":    {set(by(s.a.Member)), ErrAlreadyMember, "already a member"},
		"no factor":          {set(by(noFactor)), ErrNoMFAFactor, "mfa factor required for support access: failed precondition"},
		"disabled at home":   {set(by(away)), ErrNoOwnOrg, "requester needs an enabled membership in an organization of their own that is neither blocked nor being deleted, and no disabled membership in any: failed precondition"},
		"emergency, at home": {s.ask(by(away), emergency), ErrNoOwnOrg, "requester needs an enabled membership"},
		"unconfirmed factor": {set(by(unconfirmed)), ErrNoMFAFactor, "mfa factor required"},
	} {
		before := s.all(t)
		_, err := s.create(tc.in)
		require.ErrorIs(t, err, tc.want, name)
		assert.ErrorContains(t, err, tc.text, name)
		assert.Equal(t, before, s.all(t), name)
	}

	edge := s.ask(func(in *NewRequest) {
		in.Reason, in.Ticket, in.Duration, in.Role = strings.Repeat("ж", 999)+"\nж ", strings.Repeat("ж", 256), 4*time.Hour, principal.RoleMember
	})
	_, err := s.create(edge)
	assert.ErrorIs(t, err, invalid, "1001 characters with the line break")
	edge.Reason = strings.Repeat("ж", 998) + "\nж "
	r, err := s.create(edge)
	require.NoError(t, err)
	assert.Equal(t, 1000, len([]rune(r.Reason)))
	before := s.all(t)
	for _, in := range []NewRequest{s.ask(), s.ask(emergency)} {
		_, err = s.create(in)
		assert.ErrorIs(t, err, ErrOpenRequest)
		assert.EqualError(t, err, "support request already open: already exists")
	}
	assert.Equal(t, before, s.all(t))

	s.exec(t, "INSERT INTO webauthn_credential (user_id, name, credential_id, public_key, aaguid) VALUES ($1, 'x', 'x', 'x', 'x')", noFactor)
	_, err = s.create(s.ask(by(noFactor), func(in *NewRequest) { in.Reason, in.Duration, in.Ticket = "1234567890", 15*time.Minute, "" }))
	assert.NoError(t, err, "a passkey is a factor; another person may ask meanwhile")
}

// TestRequesterName: the name in the history of the organization is never the
// address, which goes with the account.
func TestRequesterName(t *testing.T) {
	s := newStand(t)
	login := s.loginOf(t, s.staff)
	for name, want := range map[string]string{"upper(email)": login, "'Sam <' || email || '>'": login, "'Sam S.'": "Sam S. (" + login + ")",
		`E'\u202emaS'`: login} {
		s.exec(t, "UPDATE users SET name = "+name+" WHERE id = $1", s.staff)
		r, err := s.create(s.ask())
		require.NoError(t, err, name)
		assert.Equal(t, want, r.RequesterName, name)
		assert.Equal(t, want, one[string](t, s, "SELECT requester_name FROM support_access_request WHERE id = $1", r.ID))
		events, mails := s.events(t, &s.a.ID), s.mails(t)
		assert.Equal(t, want, events[len(events)-1].Data["requester_name"], name)
		assert.Equal(t, want, mails[len(mails)-1].Data["requester"], name)
		assert.True(t, strings.HasPrefix(s.channels.events[len(s.channels.events)-1].Text, want+" requests "), name)
		s.noAddress(t)
		s.exec(t, "UPDATE support_access_request SET status = 'denied' WHERE id = $1", r.ID)
	}
}

// TestRequestAccessNeedsAdmin: the session and, under the lock, the account must be
// those of an instance admin.
func TestRequestAccessNeedsAdmin(t *testing.T) {
	s := newStand(t)
	before := s.all(t)
	_, err := s.svc.RequestAccess(t.Context(), s.ask(emergency))
	require.ErrorIs(t, err, apperr.ErrUnauthenticated)
	_, err = s.svc.RequestAccess(principal.With(t.Context(), principal.Principal{UserID: s.staff, OrgID: s.home, Role: principal.RoleOwner}), s.ask(emergency))
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	run := uuid.New()
	_, err = s.svc.RequestAccess(principal.With(t.Context(), principal.Principal{UserID: s.staff, OrgID: s.home, Role: principal.RoleOwner,
		InstanceAdmin: true, AgentID: &run, RunID: &run}), s.ask(emergency))
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an agent of an admin")
	s.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", s.staff)
	_, err = s.svc.RequestAccess(s.as(s.staff), s.ask(emergency))
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a session from before the change")
	assert.EqualError(t, err, "instance admin required: permission denied")
	assert.Equal(t, before, s.all(t))
	s.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", s.staff)
	_, err = s.svc.RequestAccess(s.as(s.staff), s.ask(emergency))
	assert.NoError(t, err)
}

// TestRequestRateLimited: the sixth request of a person to one organization within an
// hour is refused and writes to nobody. Another organization and another person have
// their own count.
func TestRequestRateLimited(t *testing.T) {
	s := newStand(t)
	other := s.newStaff(t, "Olaf")
	// Four calls in this and the next hour: the test may cross into it.
	s.exec(t, `INSERT INTO rate_limit (key, window_start, count)
		SELECT 'support_request:' || $1::uuid || ':' || $2::uuid, to_timestamp(floor(extract(epoch FROM now()) / 3600) * 3600) + w * interval '1 hour', 4
		FROM generate_series(0, 1) AS w`, s.staff, s.a.ID)
	r, err := s.svc.RequestAccess(s.as(s.staff), s.ask())
	require.NoError(t, err, "control: the fifth")
	assert.Equal(t, []int32{4, 5}, one[[]int32](t, s, "SELECT array_agg(count ORDER BY count) FROM rate_limit"), "within the hour")
	s.exec(t, "UPDATE support_access_request SET status = 'denied' WHERE id = $1", r.ID)
	s.exec(t, "UPDATE rate_limit SET count = 5")

	before := s.all(t)
	_, err = s.svc.RequestAccess(s.as(s.staff), s.ask())
	require.ErrorIs(t, err, apperr.ErrResourceExhausted)
	assert.EqualError(t, err, "too many support requests: too many requests")
	assert.Equal(t, before, s.all(t))

	_, err = s.svc.RequestAccess(s.as(other), s.ask())
	assert.NoError(t, err, "another person")
	third := s.ask(func(in *NewRequest) { in.OrgID = s.home })
	_, err = s.svc.RequestAccess(s.as(s.staff), third)
	assert.ErrorIs(t, err, ErrAlreadyMember, "another organization: past the limit")
	assert.Equal(t, 1, one[int](t, s, "SELECT sum(count) FROM rate_limit WHERE key LIKE '%:' || $1::uuid", s.home), "a refused request counts")

	_, err = dbtest.OwnerPool(t, s.pool).Exec(t.Context(), "DROP TABLE rate_limit")
	require.NoError(t, err)
	_, err = s.svc.RequestAccess(s.as(s.newStaff(t, "Nora")), s.ask())
	assert.ErrorContains(t, err, "rate_limit", "no count, no request")
}

// TestSupportAccessPendingDeletionRejected: no request, no emergency access and no
// start in an organization that is being deleted.
func TestSupportAccessPendingDeletionRejected(t *testing.T) {
	s := newStand(t)
	r, err := s.create(s.ask())
	require.NoError(t, err)
	other := s.newStaff(t, "Olaf")
	for set, want := range map[string]error{
		"state = 'pending_deletion', purge_after = now(), purge_started_at = NULL":  orgstate.ErrPendingDeletion,
		"state = 'pending_deletion', purge_after = now(), purge_started_at = now()": orgstate.ErrPurging,
	} {
		s.exec(t, "UPDATE organization SET "+set+" WHERE id = $1", s.a.ID)
		before := s.all(t)
		_, err = s.create(s.ask(by(other)))
		require.ErrorIs(t, err, want)
		_, err = s.create(s.ask(by(other), emergency))
		require.ErrorIs(t, err, want)
		require.ErrorIs(t, s.grant(r), want)
		assert.Equal(t, before, s.all(t))
	}
	assert.Equal(t, "pending", one[string](t, s, "SELECT status FROM support_access_request WHERE id = $1", r.ID))
	s.exec(t, "UPDATE organization SET state = 'active', purge_after = NULL, purge_started_at = NULL WHERE id = $1", s.a.ID)
	assert.NoError(t, s.grant(r), "control")
}

// TestSupportAccessSuspendedAllowed: a suspended organization can get help.
func TestSupportAccessSuspendedAllowed(t *testing.T) {
	s := newStand(t)
	s.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", s.a.ID)
	r, err := s.create(s.ask())
	require.NoError(t, err)
	assert.Len(t, s.mails(t), 2)
	require.NoError(t, s.grant(r))
	other, err := s.create(s.ask(by(s.newStaff(t, "Olaf")), emergency))
	require.NoError(t, err)
	assert.Equal(t, "active", other.Status)
	assert.Equal(t, 2, one[int](t, s, "SELECT count(*) FROM membership WHERE org_id = $1 AND role = 'admin' AND support_request_id IS NOT NULL", s.a.ID))
}
