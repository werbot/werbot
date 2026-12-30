package instance_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/instance"
	"github.com/werbot/werbot/internal/platform/principal"
)

// targets are what the calls change: the account that DeleteUser deletes, an
// organization for each change of a state and an instance admin.
type targets struct {
	email                                string
	toSuspend, toResume, toDelete, admin uuid.UUID
}

// targets adds the organizations, of which one is suspended, and the instance admin, for
// calls about user.
func (s stand) targets(t *testing.T, user uuid.UUID) targets {
	t.Helper()
	on := targets{s.emailOf(t, user), s.NewOrg(t, "s").ID, s.NewOrg(t, "r").ID, s.NewOrg(t, "d").ID, s.newAdmin(t)}
	s.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", on.toResume)
	return on
}

// calls are one request of every method of InstanceService.
func calls(api werbotv1connect.InstanceServiceHandler, on targets) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"ListOrganizations": func(ctx context.Context) error {
			_, err := api.ListOrganizations(ctx, connect.NewRequest(&werbotv1.ListOrganizationsRequest{}))
			return err
		},
		"CreateOrganization": func(ctx context.Context) error {
			_, err := api.CreateOrganization(ctx, connect.NewRequest(&werbotv1.InstanceServiceCreateOrganizationRequest{
				Name: "New", OwnerEmail: "new-owner@example.test"}))
			return err
		},
		"GetInstanceSettings": func(ctx context.Context) error {
			_, err := api.GetInstanceSettings(ctx, connect.NewRequest(&werbotv1.GetInstanceSettingsRequest{}))
			return err
		},
		"UpdateInstanceSettings": func(ctx context.Context) error {
			_, err := api.UpdateInstanceSettings(ctx, connect.NewRequest(&werbotv1.UpdateInstanceSettingsRequest{
				Settings: &werbotv1.InstanceSettings{OrgCreation: "users"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"org_creation"}}}))
			return err
		},
		"ListInstanceAudit": func(ctx context.Context) error {
			_, err := api.ListInstanceAudit(ctx, connect.NewRequest(&werbotv1.ListInstanceAuditRequest{}))
			return err
		},
		"DeleteUser": func(ctx context.Context) error {
			_, err := api.DeleteUser(ctx, connect.NewRequest(&werbotv1.DeleteUserRequest{Email: on.email}))
			return err
		},
		"ListInstanceAdmins": func(ctx context.Context) error {
			_, err := api.ListInstanceAdmins(ctx, connect.NewRequest(&werbotv1.ListInstanceAdminsRequest{}))
			return err
		},
		"RemoveInstanceAdmin": func(ctx context.Context) error {
			_, err := api.RemoveInstanceAdmin(ctx, connect.NewRequest(&werbotv1.RemoveInstanceAdminRequest{UserId: on.admin.String()}))
			return err
		},
		"SuspendOrganization": func(ctx context.Context) error {
			_, err := api.SuspendOrganization(ctx, connect.NewRequest(&werbotv1.SuspendOrganizationRequest{OrgId: on.toSuspend.String()}))
			return err
		},
		"ResumeOrganization": func(ctx context.Context) error {
			_, err := api.ResumeOrganization(ctx, connect.NewRequest(&werbotv1.ResumeOrganizationRequest{OrgId: on.toResume.String()}))
			return err
		},
		"DeleteOrganization": func(ctx context.Context) error {
			_, err := api.DeleteOrganization(ctx, connect.NewRequest(&werbotv1.InstanceServiceDeleteOrganizationRequest{OrgId: on.toDelete.String()}))
			return err
		},
	}
}

// TestInstanceServiceRequiresInstanceAdmin: each method works for the
// instance admin and refuses an owner without the flag, an agent run token
// and a request without a user; a refused call changes nothing.
func TestInstanceServiceRequiresInstanceAdmin(t *testing.T) {
	s := newStand(t)
	a, b := s.NewOrg(t, "a"), s.NewOrg(t, "b")
	for name, call := range calls(s.api, s.targets(t, a.Member)) {
		require.NoError(t, call(t.Context()), "control: the instance admin: %s", name)
	}
	require.Len(t, calls(s.api, targets{}), werbotv1.File_werbot_v1_instance_proto.Services().ByName("InstanceService").Methods().Len())
	s.exec(t, "UPDATE installation SET org_creation = 'admins'")
	state := func() []any {
		return []any{s.count(t, "organization"), s.count(t, "users"), s.count(t, "users WHERE instance_admin"), s.count(t, "one_time_token"),
			s.count(t, "installation WHERE org_creation = 'admins'"), s.count(t, "organization WHERE state = 'active'"), s.events(t, nil)}
	}
	onB := s.targets(t, b.Member)
	before := state()

	for _, tc := range []struct {
		who  string
		hc   *http.Client
		code connect.Code
		text string
	}{
		{"an owner without the flag", s.ClientAs(t, b, b.Owner), connect.CodePermissionDenied, "instance admin required"},
		{"an agent run token", s.BearerAs(t, b, b.Member, b.AgentRun), connect.CodePermissionDenied, "not allowed for agent tokens"},
		{"nobody", http.DefaultClient, connect.CodeUnauthenticated, "unauthenticated"},
	} {
		for name, call := range calls(werbotv1connect.NewInstanceServiceClient(tc.hc, s.URL), onB) {
			assertCode(t, tc.code, tc.text, call(t.Context()), tc.who+": "+name)
		}
	}
	assert.Equal(t, before, state(), "a refused call changes nothing")
}

// TestInstanceServiceChecksFirst: the service itself refuses before it does
// any work: it has no database, accounts or journal here.
func TestInstanceServiceChecksFirst(t *testing.T) {
	agent := uuid.New()
	for who, p := range map[string]principal.Principal{
		"an owner without the flag": {UserID: uuid.New(), OrgID: uuid.New(), Role: principal.RoleOwner},
		"an agent run token":        {UserID: uuid.New(), OrgID: uuid.New(), Role: principal.RoleOwner, InstanceAdmin: true, AgentID: &agent},
	} {
		for name, call := range calls(instance.NewHandler(instance.New(nil, nil, nil, nil, nil)), targets{email: "x@example.test"}) {
			assertCode(t, connect.CodePermissionDenied, "instance admin required", call(principal.With(t.Context(), p)), who+": "+name)
		}
	}
	for name, call := range calls(instance.NewHandler(instance.New(nil, nil, nil, nil, nil)), targets{email: "x@example.test"}) {
		assertCode(t, connect.CodeUnauthenticated, "unauthenticated", call(t.Context()), name)
	}
}

// TestInstanceOrganizationFields: an instance admin sees only metadata of an
// organization. A new field needs a decision that it is no data of it.
func TestInstanceOrganizationFields(t *testing.T) {
	got := map[string]int{}
	fields := (&werbotv1.InstanceOrganization{}).ProtoReflect().Descriptor().Fields()
	for i := range fields.Len() {
		got[string(fields.Get(i).Name())] = int(fields.Get(i).Number())
	}
	assert.Equal(t, map[string]int{"id": 1, "name": 2, "state": 3, "created_at": 4, "parent_id": 5, "members": 6, "active_30d": 7}, got)
}

func TestInstanceRequestRules(t *testing.T) {
	long := strings.Repeat("é", 128)
	valid := func(m proto.Message) { t.Helper(); assert.NoError(t, protovalidate.Validate(m)) }
	refused := func(m proto.Message) { t.Helper(); assert.Error(t, protovalidate.Validate(m)) }

	valid(&werbotv1.CreateOrganizationRequest{Name: long})
	refused(&werbotv1.CreateOrganizationRequest{Name: long + "x"})
	refused(&werbotv1.CreateOrganizationRequest{})
	valid(&werbotv1.InstanceServiceCreateOrganizationRequest{Name: long, OwnerEmail: "o@example.test"})
	refused(&werbotv1.InstanceServiceCreateOrganizationRequest{Name: long + "x", OwnerEmail: "o@example.test"})
	refused(&werbotv1.InstanceServiceCreateOrganizationRequest{OwnerEmail: "o@example.test"})
	refused(&werbotv1.InstanceServiceCreateOrganizationRequest{Name: "New", OwnerEmail: "o"})
	refused(&werbotv1.DeleteUserRequest{Email: "o"})
	refused(&werbotv1.UpdateInstanceSettingsRequest{Settings: &werbotv1.InstanceSettings{OrgCreation: "users"}})
	refused(&werbotv1.ListOrganizationsRequest{Page: -1})
	refused(&werbotv1.ListOrganizationsRequest{PageSize: -1})
	refused(&werbotv1.ListInstanceAdminsRequest{Page: -1})
	refused(&werbotv1.ListInstanceAdminsRequest{PageSize: -1})
	valid(&werbotv1.RemoveInstanceAdminRequest{UserId: uuid.NewString()})
	refused(&werbotv1.RemoveInstanceAdminRequest{UserId: "x"})
	refused(&werbotv1.RemoveInstanceAdminRequest{})
	refused(&werbotv1.ListInstanceAuditRequest{Page: 10_000_001})
	refused(&werbotv1.ListInstanceAuditRequest{Action: strings.Repeat("a", 65)})
}
