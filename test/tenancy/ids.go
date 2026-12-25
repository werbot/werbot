package tenancy

import (
	"maps"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// tenantIDs is the id map of tn with the ids of seeds, which win.
func tenantIDs(t testing.TB, sys *pgxpool.Pool, tn werbottest.Tenant, seeds []Seed) map[string]uuid.UUID {
	t.Helper()
	ids := idMap(tn)
	for _, seed := range seeds {
		maps.Copy(ids, seed(t, sys, tn))
	}
	return ids
}

// idMap gives the object of tn an id field of a request names, by key
// "<Service>.<Method>.<field>", "<Service>.<field>" or "<field>" (lookup
// tries them in this order); a repeated "<x>_ids" field takes "<x>_id".
func idMap(tn werbottest.Tenant) map[string]uuid.UUID {
	ids := map[string]uuid.UUID{
		"resource_id": tn.Resource, "gateway_id": tn.Pool, "pool_id": tn.Pool, "instance_id": tn.Instance,
		"session_id": tn.Session, "user_id": tn.Member, "member_id": tn.Member, "subject_id": tn.Member,
		"sponsor_user_id": tn.Member, "actor_user_id": tn.Member, "target_id": tn.Member, "team_id": tn.Team,
		"agent_id": tn.Agent, "run_id": tn.AgentRun, "approval_id": tn.AccessRequest, "request_id": tn.AccessRequest,
		"grant_id": tn.Grant, "policy_id": tn.ApprovalPolicy, "binding_id": tn.Binding, "lock_id": tn.Lock,
		"idp_id": tn.IDP, "sink_id": tn.AuditSink, "store_id": tn.SecretStore, "host_id": tn.Host,
		"cli_session_id": tn.CLISession, "preset_id": tn.Preset, "parent_id": tn.Session,

		"ResourceService.id": tn.Resource, "GatewayService.id": tn.Pool, "SessionService.id": tn.Session,
		"MemberService.id": tn.Member, "TeamService.id": tn.Team, "AgentService.id": tn.Agent,
		"AccessRequestService.id": tn.AccessRequest, "ApprovalPolicyService.id": tn.ApprovalPolicy,
		"LockService.id": tn.Lock, "AuditSinkService.id": tn.AuditSink, "SecretStoreService.id": tn.SecretStore,
		"ResourcePresetService.id": tn.Preset, "HostService.id": tn.Host, "IdentityProviderService.id": tn.IDP,
		"CLISessionService.id": tn.CLISession, "AccessService.id": tn.Binding, "SSHKeyService.id": tn.SSHKey,
		"AgentProfileService.id": tn.AgentProfile, "AuditService.id": tn.AuditEvent, "MFAService.id": tn.MFAFactor,
		"MFAChallengeService.id": tn.MFAChallenge, "OrganizationService.id": tn.DomainID,

		"AgentService.GetRun.id": tn.AgentRun, "AgentService.EndRun.id": tn.AgentRun, "AgentService.ResumeRun.id": tn.AgentRun,
		"AgentService.FinishToolCall.id": tn.ToolCall, "AccessRequestService.RevokeGrant.id": tn.Grant,
		"GatewayService.DeleteGatewayInstance.id": tn.Instance, "GatewayService.RevokeJoinToken.id": tn.JoinToken,
		"HostService.RevokeJoinToken.id": tn.HostJoinToken, "AuditService.ListEvents.target_id": tn.Resource,
	}
	// PolicyService: the rule kind of an id is in the method name.
	rules := map[string]uuid.UUID{"CommandRule": tn.CommandRule, "CustomPolicy": tn.CustomPolicy, "MFARule": tn.MFARule,
		"PathRule": tn.PathRule, "TerminalRule": tn.TerminalRule, "ClassRule": tn.ClassRule}
	for kind, id := range rules {
		for _, verb := range []string{"Update", "Delete"} {
			ids["PolicyService."+verb+kind+".id"] = id
		}
	}
	return ids
}

// lookup finds the id of field (a repeated field: its singular name) of m.
func lookup(ids map[string]uuid.UUID, m protoreflect.MethodDescriptor, field string) (uuid.UUID, bool) {
	svc := string(m.Parent().Name())
	for _, key := range []string{svc + "." + string(m.Name()) + "." + field, svc + "." + field, field} {
		if id, ok := ids[key]; ok {
			return id, true
		}
	}
	return uuid.Nil, false
}

// isID reports whether f carries object ids: a string "id" or "<x>_id", or a
// repeated string "<x>_ids".
func isID(f protoreflect.FieldDescriptor) bool {
	name := string(f.Name())
	switch {
	case f.Kind() != protoreflect.StringKind || f.IsMap():
		return false
	case f.IsList():
		return strings.HasSuffix(name, "_ids")
	}
	return name == "id" || strings.HasSuffix(name, "_id")
}
