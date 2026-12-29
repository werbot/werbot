package supportaccess

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

func (s *stand) askRPC(emergency bool) *werbotv1.RequestAccessRequest {
	return &werbotv1.RequestAccessRequest{OrgId: s.a.ID.String(), Reason: reason, Ticket: "SUP-42", Role: werbotv1.Role_ROLE_MEMBER,
		Duration: durationpb.New(30 * time.Minute), Emergency: emergency}
}

// TestRPCAnswer: every field of a request reaches the caller. The address of the person
// is for instance admins and never for the organization; who decided is for the
// organization and never for the person.
func TestRPCAnswer(t *testing.T) {
	s := newStand(t)
	h := NewHandler(s.svc)
	res, err := h.RequestAccess(s.as(s.staff), connect.NewRequest(s.askRPC(false)))
	require.NoError(t, err)
	asked := res.Msg.GetRequest()
	id := uuid.MustParse(asked.GetId())
	r := s.now(t, id)
	want := &werbotv1.SupportAccessRequest{Id: r.ID.String(), OrgId: s.a.ID.String(), OrgName: s.a.Name, RequestedBy: s.staff.String(),
		RequesterName: s.name, RequesterEmail: s.emailOf(t, s.staff), Reason: reason, Ticket: "SUP-42", Role: werbotv1.Role_ROLE_MEMBER,
		Duration: durationpb.New(30 * time.Minute), Status: "pending", ExpiresAt: timestamppb.New(r.ExpiresAt), CreatedAt: timestamppb.New(r.CreatedAt)}
	assert.True(t, proto.Equal(want, asked), "%v\n%v", want, asked)
	assert.Equal(t, principal.RoleMember, r.Role)

	s.exec(t, "UPDATE support_access_request SET mail_failed_at = now() WHERE id = $1", id)
	owner := principal.With(t.Context(), owner(s.a.ID, s.a.Owner))
	denied, err := h.DenyRequest(owner, connect.NewRequest(&werbotv1.DenyRequestRequest{Id: id.String()}))
	require.NoError(t, err)
	r = s.now(t, id)
	want.RequesterEmail, want.DecidedBy, want.DecidedAt = "", s.a.Owner.String(), timestamppb.New(*r.DecidedAt)
	want.Status, want.ExpiresAt, want.MailFailed, want.OrgName = "denied", timestamppb.New(r.ExpiresAt), true, ""
	assert.True(t, proto.Equal(want, denied.Msg.GetRequest()), "%v\n%v", want, denied.Msg.GetRequest())

	want.OrgName = s.a.Name
	list, err := h.ListRequests(owner, connect.NewRequest(&werbotv1.SupportAccessServiceListRequestsRequest{Status: "denied"}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetRequests(), 1)
	assert.True(t, proto.Equal(want, list.Msg.GetRequests()[0]), "the organization")
	list, err = h.ListRequests(owner, connect.NewRequest(&werbotv1.SupportAccessServiceListRequestsRequest{Status: "active"}))
	require.NoError(t, err)
	assert.Empty(t, list.Msg.GetRequests(), "of another status")

	want.RequesterEmail, want.DecidedBy = s.emailOf(t, s.staff), ""
	own, err := h.ListRequests(s.as(s.staff), connect.NewRequest(&werbotv1.SupportAccessServiceListRequestsRequest{Mine: true}))
	require.NoError(t, err)
	require.Len(t, own.Msg.GetRequests(), 1)
	assert.True(t, proto.Equal(want, own.Msg.GetRequests()[0]), "the person")
	got, err := h.GetRequest(s.as(s.staff), connect.NewRequest(&werbotv1.SupportAccessServiceGetRequestRequest{Id: id.String()}))
	require.NoError(t, err)
	assert.True(t, proto.Equal(want, got.Msg.GetRequest()))

	former := principal.With(t.Context(), principal.Principal{UserID: s.staff, OrgID: s.home, Role: principal.RoleOwner})
	got, err = h.GetRequest(former, connect.NewRequest(&werbotv1.SupportAccessServiceGetRequestRequest{Id: id.String()}))
	require.NoError(t, err)
	assert.Empty(t, got.Msg.GetRequest().GetRequesterEmail(), "no instance admin any more")
	assert.Empty(t, got.Msg.GetRequest().GetDecidedBy())
}

// TestRPCStart: the answers about an access have its times, and each method does what
// its name says.
func TestRPCStart(t *testing.T) {
	s := newStand(t)
	h := NewHandler(s.svc)
	owner := principal.With(t.Context(), owner(s.a.ID, s.a.Owner))
	r := s.waiting(t)
	approved, err := h.ApproveRequest(owner, connect.NewRequest(&werbotv1.ApproveRequestRequest{Id: r.ID.String()}))
	require.NoError(t, err)
	got, now := approved.Msg.GetRequest(), s.now(t, r.ID)
	assert.Equal(t, "active", got.GetStatus())
	assert.True(t, now.StartedAt.Equal(got.GetStartedAt().AsTime()))
	assert.True(t, now.ExpiresAt.Equal(got.GetExpiresAt().AsTime()))
	assert.Equal(t, s.a.Owner.String(), got.GetDecidedBy())
	revoked, err := h.RevokeAccess(owner, connect.NewRequest(&werbotv1.RevokeAccessRequest{Id: r.ID.String()}))
	require.NoError(t, err)
	assert.Equal(t, "revoked", revoked.Msg.GetRequest().GetStatus())
	assert.Zero(t, s.members(t, r))

	r = s.active(t)
	ended, err := h.EndAccess(s.as(s.staff), connect.NewRequest(&werbotv1.EndAccessRequest{Id: r.ID.String()}))
	require.NoError(t, err)
	assert.Equal(t, "ended", ended.Msg.GetRequest().GetStatus())

	emergency, err := h.RequestAccess(s.as(s.staff), connect.NewRequest(s.askRPC(true)))
	require.NoError(t, err)
	assert.Equal(t, "active", emergency.Msg.GetRequest().GetStatus())
	assert.True(t, emergency.Msg.GetRequest().GetEmergency())
}

// TestRPCEmergencyRefused: the message of a refused emergency access says from when
// one is possible again, in the form that the API promises, and nothing about the
// organization.
func TestRPCEmergencyRefused(t *testing.T) {
	s := newStand(t)
	h := NewHandler(s.svc)
	refused := func(want string, since time.Time) {
		t.Helper()
		_, err := h.RequestAccess(s.as(s.newStaff(t, "Olaf")), connect.NewRequest(s.askRPC(true)))
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		var ce *connect.Error
		require.ErrorAs(t, err, &ce)
		assert.Empty(t, ce.Details())
		at, rest, ok := strings.Cut(strings.TrimPrefix(ce.Message(), "possible again at "), ": ")
		require.True(t, ok, ce.Message())
		assert.Equal(t, want+": failed precondition", rest)
		next, err := time.Parse("2006-01-02T15:04:05Z", at)
		require.NoError(t, err)
		assert.WithinDuration(t, since.Add(24*time.Hour), next, time.Second)
		assert.False(t, next.Before(since.Add(24*time.Hour)), "not a moment too early")
	}
	res, err := h.RequestAccess(s.as(s.staff), connect.NewRequest(s.askRPC(true)))
	require.NoError(t, err, "control")
	first := uuid.MustParse(res.Msg.GetRequest().GetId())
	refused("emergency support access was already used in the last 24 hours", *s.now(t, first).StartedAt)

	s.exec(t, "UPDATE support_access_request SET started_at = now() - interval '25 hours' WHERE id = $1", first)
	r := s.waiting(t, by(s.newStaff(t, "Ann")))
	_, err = h.DenyRequest(principal.With(t.Context(), owner(s.a.ID, s.a.Owner)), connect.NewRequest(&werbotv1.DenyRequestRequest{Id: r.ID.String()}))
	require.NoError(t, err)
	refused("support access was denied in the last 24 hours", *s.now(t, r.ID).DecidedAt)
}

// TestRPCNobody: without a session every method is unauthenticated, before it reads
// anything.
func TestRPCNobody(t *testing.T) {
	h := NewHandler(New(Config{})) // no database
	id, ctx := uuid.NewString(), context.Background()
	for name, call := range map[string]func() error{
		"RequestAccess": func() error {
			_, err := h.RequestAccess(ctx, connect.NewRequest(&werbotv1.RequestAccessRequest{OrgId: id}))
			return err
		},
		"ListRequests": func() error {
			_, err := h.ListRequests(ctx, connect.NewRequest(&werbotv1.SupportAccessServiceListRequestsRequest{}))
			return err
		},
		"GetRequest": func() error {
			_, err := h.GetRequest(ctx, connect.NewRequest(&werbotv1.SupportAccessServiceGetRequestRequest{Id: id}))
			return err
		},
		"ApproveRequest": func() error {
			_, err := h.ApproveRequest(ctx, connect.NewRequest(&werbotv1.ApproveRequestRequest{Id: id}))
			return err
		},
		"DenyRequest": func() error {
			_, err := h.DenyRequest(ctx, connect.NewRequest(&werbotv1.DenyRequestRequest{Id: id}))
			return err
		},
		"RevokeAccess": func() error {
			_, err := h.RevokeAccess(ctx, connect.NewRequest(&werbotv1.RevokeAccessRequest{Id: id}))
			return err
		},
		"EndAccess": func() error {
			_, err := h.EndAccess(ctx, connect.NewRequest(&werbotv1.EndAccessRequest{Id: id}))
			return err
		},
	} {
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(call()), name)
	}
}

// TestBannerHasNoAddress: what the banner takes from Active is the name with the login,
// the end and the kind of the access.
func TestBannerHasNoAddress(t *testing.T) {
	s := newStand(t)
	s.exec(t, "UPDATE users SET name = email WHERE id = $1", s.staff)
	r, err := s.create(s.ask(emergency))
	require.NoError(t, err)
	r = s.now(t, r.ID)
	active := func() (out []Active) {
		t.Helper()
		tx, err := s.sys.Begin(t.Context())
		require.NoError(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck // only reads
		out, err = s.svc.Active(t.Context(), tx, s.a.ID)
		require.NoError(t, err)
		return out
	}
	got := active()
	assert.Equal(t, []Active{{r.ID, r.ExpiresAt, s.loginOf(t, s.staff), true, ""}}, got)
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "@")
	s.timeUp(t, r)
	assert.Empty(t, active(), "over, though nobody has closed it yet")
}
