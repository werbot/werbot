package instance_test

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/instance"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestListOrganizationsMetadata: every organization, oldest first, with the
// number of its members and of the people active in it, in pages.
func TestListOrganizationsMetadata(t *testing.T) {
	s := newStand(t)
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	s.exec(t, "UPDATE organization SET created_at = now() - interval '1 year' WHERE id = $1", b.ID)
	s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'test' WHERE org_id = $1 AND user_id = $2", a.ID, a.Member)
	s.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", b.ID, b.Member)
	_, request := dbtest.NewSupport(t, s.Pool, dbtest.Tenant{ID: a.ID, Name: a.Name})
	dbtest.GrantSupport(t, s.Pool, request)
	s.exec(t, "DELETE FROM usage_daily WHERE org_id = ANY($1)", []uuid.UUID{a.ID, b.ID})
	s.active(t, a.ID, "human", a.Owner, 0)
	s.active(t, a.ID, "human", a.Owner, 1)
	s.active(t, a.ID, "human", a.Admin, 29)
	s.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", b.ID)
	list := func(page, size int32) *werbotv1.ListOrganizationsResponse {
		t.Helper()
		res, err := s.api.ListOrganizations(t.Context(), connect.NewRequest(&werbotv1.ListOrganizationsRequest{Page: page, PageSize: size}))
		require.NoError(t, err)
		return res.Msg
	}

	type row struct {
		id, name, state string
		members, active int64
	}
	var got []row
	for _, o := range list(0, 0).GetOrganizations() {
		got = append(got, row{o.GetId(), o.GetName(), o.GetState(), o.GetMembers(), o.GetActive_30D()})
	}
	assert.Equal(t, []row{
		{b.ID.String(), b.Name, "suspended", 2, 0},
		{s.OrgID.String(), "Acme", "active", 1, 1}, // its owner set it up
		{a.ID.String(), a.Name, "active", 3, 2},    // a disabled member is a member, support is not
	}, got)

	first, last := list(1, 2), list(2, 2)
	assert.Len(t, first.GetOrganizations(), 2)
	assert.EqualValues(t, 2, first.GetNextPage())
	require.Len(t, last.GetOrganizations(), 1)
	assert.Equal(t, a.ID.String(), last.GetOrganizations()[0].GetId())
	assert.Zero(t, last.GetNextPage())

	s.exec(t, "INSERT INTO organization (name) SELECT 'many' FROM generate_series(1, 200)")
	assert.Len(t, list(0, 0).GetOrganizations(), 50, "the default page")
	assert.Len(t, list(0, 1000).GetOrganizations(), 200, "the largest page")
}

// TestListOrganizationsActiveFromUsage: active_30d is the people of the
// organization with a usage_daily row on the last 30 UTC days; agents, older
// rows, other organizations and audit events without a row do not count.
func TestListOrganizationsActiveFromUsage(t *testing.T) {
	s := newStand(t)
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	s.exec(t, "DELETE FROM usage_daily WHERE org_id = ANY($1)", []uuid.UUID{a.ID, b.ID})
	s.active(t, a.ID, "human", a.Owner, 1)
	s.active(t, a.ID, "human", a.Admin, 29)
	s.active(t, a.ID, "human", a.Member, 30)
	s.active(t, a.ID, "agent", uuid.New(), 1)
	s.exec(t, `INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, target_type, target_id)
		VALUES ($1, $2, 'user', 'test.active', '', ''), ($3, $4, 'user', 'test.active', '', '')`, a.ID, a.Member, b.ID, b.Member)

	res, err := s.api.ListOrganizations(t.Context(), connect.NewRequest(&werbotv1.ListOrganizationsRequest{}))
	require.NoError(t, err)
	got := map[string]int64{}
	for _, o := range res.Msg.GetOrganizations() {
		got[o.GetId()] = o.GetActive_30D()
	}
	assert.EqualValues(t, 2, got[a.ID.String()])
	assert.EqualValues(t, 0, got[b.ID.String()])
}

// TestListOrganizationsSameTime: organizations created at the same moment are
// listed by id, so paging shows each once; created_at is that moment.
func TestListOrganizationsSameTime(t *testing.T) {
	s := newStand(t)
	at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	want := make([]string, 20)
	for i := range want { // random ids: the order of the rows is not theirs
		want[i] = uuid.NewString()
		s.exec(t, "INSERT INTO organization (id, name, created_at) VALUES ($1, 'same', $2)", want[i], at)
	}
	slices.Sort(want)

	var got []string
	for page := int32(1); page != 0; {
		res, err := s.api.ListOrganizations(t.Context(), connect.NewRequest(&werbotv1.ListOrganizationsRequest{Page: page, PageSize: 7}))
		require.NoError(t, err)
		for _, o := range res.Msg.GetOrganizations() {
			got = append(got, o.GetId())
			if o.GetName() == "same" {
				assert.Equal(t, at, o.GetCreatedAt().AsTime())
			}
		}
		page = res.Msg.GetNextPage()
	}
	assert.Equal(t, append(want, s.OrgID.String()), got)
}

// TestInstanceCreateOrganizationNoMembership: the instance admin creates an
// organization for somebody else: it starts without members, the admin gets
// no access to it, and whoever accepts the invitation owns it.
func TestInstanceCreateOrganizationNoMembership(t *testing.T) {
	s := newStand(t)
	res, err := s.api.CreateOrganization(t.Context(), connect.NewRequest(&werbotv1.InstanceServiceCreateOrganizationRequest{
		Name: "Globex", OwnerEmail: "Hank@Example.test"}))
	require.NoError(t, err)
	got := res.Msg.GetOrganization()
	id, err := uuid.Parse(got.GetId())
	require.NoError(t, err)
	assert.Equal(t, "Globex", got.GetName())
	assert.Equal(t, "active", got.GetState())
	assert.NotNil(t, got.GetCreatedAt())
	assert.Zero(t, got.GetMembers())
	assert.Zero(t, s.count(t, "membership WHERE org_id = $1", id), "the instance admin joins nothing")
	assert.Equal(t, 1, s.count(t, "membership WHERE user_id = $1", s.OwnerID), "control: the admin's own membership")
	assert.Equal(t, 1, s.count(t, "org_setting WHERE org_id = $1", id))
	created := by(s.OwnerID, "instance.org.create", "organization", id.String(), map[string]any{"org_id": id.String(), "name": "Globex"})
	assert.Equal(t, []event{created}, s.events(t, nil))
	orgEvents := s.events(t, &id)
	require.Len(t, orgEvents, 1)
	assert.Equal(t, "member.invite", orgEvents[0].Action)
	assert.Equal(t, map[string]any{"email": "hank@example.test", "role": "owner"}, orgEvents[0].Data)

	token := s.inviteToken(t, "hank@example.test")
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	hank := &http.Client{Jar: jar}
	_, err = werbotv1connect.NewMemberServiceClient(hank, s.URL).AcceptInvite(t.Context(), connect.NewRequest(&werbotv1.AcceptInviteRequest{
		Token: token, Login: "hank", Name: "Hank", Password: "hank test password"}))
	require.NoError(t, err)
	me, err := werbotv1connect.NewAuthServiceClient(hank, s.URL).GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
	require.NoError(t, err)
	assert.Equal(t, id.String(), me.Msg.GetOrganization().GetId())
	assert.Equal(t, werbotv1.Role_ROLE_OWNER, me.Msg.GetRole())
	assert.False(t, me.Msg.GetInstanceAdmin())
	assert.Equal(t, 1, s.count(t, "membership WHERE org_id = $1", id))
}

func TestInstanceSettings(t *testing.T) {
	s := newStand(t)
	stored := func() string {
		t.Helper()
		res, err := s.api.GetInstanceSettings(t.Context(), connect.NewRequest(&werbotv1.GetInstanceSettingsRequest{}))
		require.NoError(t, err)
		return res.Msg.GetSettings().GetOrgCreation()
	}
	update := func(value string, paths ...string) (*werbotv1.InstanceSettings, error) {
		res, err := s.api.UpdateInstanceSettings(t.Context(), connect.NewRequest(&werbotv1.UpdateInstanceSettingsRequest{
			Settings: &werbotv1.InstanceSettings{OrgCreation: value}, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetSettings(), nil
	}
	assert.Equal(t, "admins", stored(), "the default")
	set, err := update("users", "org_creation")
	require.NoError(t, err)
	assert.Equal(t, "users", set.GetOrgCreation())
	assert.Equal(t, "users", stored())

	_, err = update("admins")
	assertCode(t, connect.CodeInvalidArgument, "update_mask is empty", err, "no path")
	_, err = update("admins", "org_creation", "id")
	assertCode(t, connect.CodeInvalidArgument, `unknown settings field "id"`, err, "an unknown path")
	_, err = update("everyone", "org_creation")
	assertCode(t, connect.CodeInvalidArgument, "org_creation must be admins or users", err, "an unknown value")
	_, err = update("", "org_creation")
	assertCode(t, connect.CodeInvalidArgument, "org_creation must be admins or users", err, "no value")
	assert.Equal(t, "users", stored(), "a refused update changes nothing")
	assert.Equal(t, []event{by(s.OwnerID, "instance.settings.update", "installation", "", map[string]any{"org_creation": "users"})}, s.events(t, nil))
}

// TestInstanceDeleteUser: the account goes from every organization, and the
// user is signed out. Refused: an unknown email, the sole owner of an
// organization and the last instance admin.
func TestInstanceDeleteUser(t *testing.T) {
	s := newStand(t)
	a := s.NewOrg(t, "a")
	del := func(email string) error {
		_, err := s.api.DeleteUser(t.Context(), connect.NewRequest(&werbotv1.DeleteUserRequest{Email: email}))
		return err
	}
	signedIn := func(hc *http.Client) error {
		_, err := werbotv1connect.NewAuthServiceClient(hc, s.URL).GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
		return err
	}
	s.exec(t, "UPDATE users SET email = 'mia@example.test' WHERE id = $1", a.Member)
	web, cli := s.ClientAs(t, a, a.Member), s.BearerAs(t, a, a.Member, uuid.Nil)
	require.NoError(t, signedIn(web), "control: the browser session")
	require.NoError(t, signedIn(cli), "control: the CLI session")

	require.NoError(t, del("Mia@Example.test"))
	assert.Zero(t, s.count(t, "users WHERE id = $1", a.Member))
	assert.Zero(t, s.count(t, "membership WHERE user_id = $1", a.Member))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(signedIn(web)))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(signedIn(cli)))
	want := []event{by(s.OwnerID, "instance.user.delete", "user", a.Member.String(), map[string]any{"email": "mia@example.test"})}
	assert.Equal(t, want, s.events(t, nil))
	assert.Equal(t, 1, s.count(t, "audit_event WHERE org_id = $1 AND action = 'member.remove' AND target_id = $2 AND actor_kind = 'system'",
		a.ID, a.Member.String()))

	assertCode(t, connect.CodeNotFound, "user not found", del("mia@example.test"), "deleted before")
	assertCode(t, connect.CodeFailedPrecondition, "sole owner of an organization", del(s.emailOf(t, a.Owner)), "the only owner of a")
	assertCode(t, connect.CodeFailedPrecondition, "last instance admin", del(s.emailOf(t, s.OwnerID)), "the caller")
	assert.Equal(t, 2, s.count(t, "users WHERE id = ANY($1)", []uuid.UUID{a.Owner, s.OwnerID}))
	assert.Equal(t, want, s.events(t, nil), "a refused deletion is no event")
}

// TestInstanceDeleteUserBusy: others hold the account until the database gives up the
// wait. The answer says that it is still there, nothing has changed, and the same call
// gets through later.
func TestInstanceDeleteUserBusy(t *testing.T) {
	s := newStand(t)
	a := s.NewOrg(t, "a")
	del := func() error {
		_, err := s.api.DeleteUser(t.Context(), connect.NewRequest(&werbotv1.DeleteUserRequest{Email: s.emailOf(t, a.Member)}))
		return err
	}
	held, err := s.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(t.Context()) //nolint:errcheck // a no-op after the first one
	_, err = held.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR UPDATE", a.Member)
	require.NoError(t, err)
	before := s.rows(t, a.ID)

	done := make(chan error, 1)
	go func() { done <- del() }()
	login := dbtest.LoginPool(t, s.Pool)
	tries := map[string]int{} // the transactions whose wait ends as statement_timeout ends it (57014), and how often it was seen
	require.Eventually(t, func() bool {
		rows, _ := login.Query(t.Context(), `SELECT pid || ' ' || xact_start || ' ' || query, pg_cancel_backend(pid) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`)
		var try string
		_, err := pgx.ForEachRow(rows, []any{&try, nil}, func() error { tries[try]++; return nil })
		require.NoError(t, err)
		return len(done) > 0
	}, 20*time.Second, 100*time.Millisecond)
	assertCode(t, connect.CodeUnavailable, "the account has not been deleted, try again later: unavailable", <-done, "busy")
	assert.Len(t, tries, 1, "a deletion is not tried again")
	assert.Equal(t, before, s.rows(t, a.ID))
	assert.Empty(t, s.events(t, nil))

	require.NoError(t, held.Rollback(t.Context()))
	require.NoError(t, del(), "control: the same call later")
	assert.Zero(t, s.count(t, "users WHERE id = $1", a.Member))
}

// fullOrgs has no place for a change of an account.
type fullOrgs struct {
	instance.Orgs
	who     uuid.UUID
	learned []string // whose plans were asked for before that
}

func (o *fullOrgs) LearnAccountPlans(_ context.Context, email string) error {
	o.learned = append(o.learned, email)
	return nil
}

func (o *fullOrgs) ChangingMembers(_ context.Context, who uuid.UUID, _ func(context.Context) error) error {
	o.who = who
	return dbx.ErrNoPlace
}

// TestInstanceDeleteUserTakesAPlace: a deletion without a place of its caller does not begin and
// says that the account is still there.
func TestInstanceDeleteUserTakesAPlace(t *testing.T) {
	orgs, me := &fullOrgs{}, principal.Principal{UserID: uuid.New(), InstanceAdmin: true}
	err := instance.New(nil, orgs, nil, nil, nil).DeleteUser(principal.With(t.Context(), me), "mia@example.test")
	require.ErrorContains(t, err, "the account has not been deleted, try again later")
	assert.Equal(t, me.UserID, orgs.who)
	assert.Equal(t, []string{"mia@example.test"}, orgs.learned, "the plans are asked for outside the place")
}
