package audit

import (
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	_ "github.com/werbot/werbot/gen/werbot/v1" // the messages that apiFields reads
)

// addressName is the name of a field with a place in the network.
var addressName = regexp.MustCompile(`(^|_)(url|uri|address|endpoint|issuer)$`)

// filterFields are the fields of the listing requests of the API. Support could guess a
// hidden text with a filter by text, so none of them may be one.
var filterFields = map[string]string{
	"AccessRequestService/ListGrants":       "active resource_id user_id",
	"AccessRequestService/ListRequests":     "page page_size scope status",
	"AccessService/ListBindings":            "resource_id",
	"AgentProfileService/ListAgentProfiles": "agent_id",
	"AgentService/ListRuns":                 "agent_id page page_size status",
	"AuditService/ListEvents":               "action actor_user_id from page page_size target_id target_type to", // target_id: an id or the name of a resource
	"CLISessionService/ListCLISessions":     "user_id",
	"GatewayService/ListJoinTokens":         "gateway_id",
	"InstanceService/ListInstanceAdmins":    "page page_size",
	"InstanceService/ListInstanceAudit":     "action from page page_size to",
	"InstanceService/ListOrganizations":     "page page_size",
	"MCPToolService/ListPins":               "resource_id",
	"ResourceService/ListResources":         "label_filter",
	"SessionService/ListSessions":           "from page page_size parent_id resource_id status to user_id",
	"SupportAccessService/ListRequests":     "mine status",
}

const (
	closedMethod = "the method is closed"
	memberDials  = "every member connects there; its writer refuses a login, query and fragment"
	ownPlace     = "a page of this server"
	instanceOnly = "only instance admins get it, and it is of their server, not of the organization"
)

// answerFields are the fields of answers whose name is that of a text or an address,
// with the decision about each.
var answerFields = map[string]string{ //nolint:gosec // names of fields, no credentials
	"AccessRequest.command":                   "hidden: access.hideText",
	"AccessRequest.explanation":               "hidden: access.hideText",
	"PlanStep.text":                           "hidden: access.hideText; ProposePlan is closed",
	"Session.command":                         "hidden: session.protoFor",
	"ToolCall.arguments":                      "hidden: agentic.Timeline.hideText",
	"RunSession.command":                      "hidden: agentic.Timeline.hideText",
	"RunApproval.command":                     "hidden: agentic.Timeline.hideText",
	"RunDenial.command":                       "hidden: agentic.Timeline.hideText",
	"ExplainCommandResponse.text":             closedMethod,
	"AgentLimits.statement_timeout":           "a duration",
	"OrgSettings.command_approval_ttl":        "a duration",
	"AuditSinkConfig.url":                     "cut: sinkFor",
	"AuditSinkConfig.address":                 "cut: sinkFor",
	"SecretStore.address":                     "cut: credential.ListSecretStores",
	"OrgSettings.llm_base_url":                "cut: identity.GetSettings",
	"Gateway.ssh_address":                     memberDials,
	"Gateway.ws_url":                          memberDials,
	"Gateway.relay_url":                       memberDials,
	"AccessibleResource.ssh_address":          memberDials,
	"AccessibleResource.ws_url":               memberDials,
	"AccessibleResource.relay_url":            memberDials,
	"IdentityProvider.issuer":                 "its writer refuses a login, query and fragment; the provider publishes it",
	"IdentityProvider.redirect_uri":           ownPlace,
	"AccessRequest.url":                       ownPlace,
	"ProposePlanResponse.url":                 ownPlace,
	"BeginStepUpResponse.url":                 "the sign-in of the caller",
	"GetAuthRequestResponse.client_uri":       "the client publishes it",
	"DenyAuthRequestResponse.redirect_url":    "the client of a sign-in that gets no key",
	"ResourceType.config_type_url":            "name of a message",
	"EnrollResponse.tunnel_url":               closedMethod,
	"ConnectResponse.authorize_url":           closedMethod,
	"EnrollTOTPResponse.otpauth_url":          closedMethod,
	"ApproveAuthRequestResponse.redirect_url": closedMethod,
	"OrgStorage.endpoint":                     closedMethod,
	"OrgExport.download_url":                  closedMethod,
	"GetWorkloadIdentityResponse.issuer":      closedMethod,
	"GetWorkloadIdentityResponse.jwks_uri":    closedMethod,

	"OIDCClient.issuer":                          ownPlace,
	"OIDCClient.discovery_url":                   ownPlace,
	"OpenAppResponse.url":                        closedMethod,
	"OpenAppTokenResponse.url":                   closedMethod,
	"OpenConsoleResponse.url":                    closedMethod,
	"ConsolePost.acs_url":                        closedMethod,
	"ApproveAppAuthRequestResponse.redirect_url": closedMethod,
	"GetSAMLIdPResponse.sso_url":                 closedMethod,
	"GetSAMLIdPResponse.metadata_url":            closedMethod,
	"RotateSAMLKeyResponse.sso_url":              closedMethod,
	"RotateSAMLKeyResponse.metadata_url":         closedMethod,
	"Installation.address":                       instanceOnly,
	"Installation.confirmed_address":             instanceOnly,
}

// apiFields are the fields of the listing requests of werbot.v1 by method, and the
// fields of all answers whose name is that of a text or an address.
func apiFields() (filters map[string]string, answers []string) {
	filters = map[string]string{}
	seen := map[protoreflect.FullName]bool{}
	var walk func(protoreflect.MessageDescriptor)
	walk = func(m protoreflect.MessageDescriptor) {
		if seen[m.FullName()] || m.ParentFile().Package() != "werbot.v1" {
			return
		}
		seen[m.FullName()] = true
		for i := range m.Fields().Len() {
			f := m.Fields().Get(i)
			if name := string(f.Name()); textKeys.MatchString(name) || addressName.MatchString(name) {
				answers = append(answers, strings.TrimPrefix(string(f.FullName()), "werbot.v1."))
			}
			if f.Message() != nil {
				walk(f.Message())
			}
		}
	}
	protoregistry.GlobalFiles.RangeFilesByPackage("werbot.v1", func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			for j := range fd.Services().Get(i).Methods().Len() {
				m := fd.Services().Get(i).Methods().Get(j)
				walk(m.Output())
				if in := m.Input().Fields(); in.Len() > 0 && (strings.HasPrefix(string(m.Name()), "List") || strings.HasPrefix(string(m.Name()), "Search")) {
					var fields []string
					for k := range in.Len() {
						fields = append(fields, string(in.Get(k).Name()))
					}
					slices.Sort(fields)
					filters[string(fd.Services().Get(i).Name())+"/"+string(m.Name())] = strings.Join(fields, " ")
				}
			}
		}
		return true
	})
	return filters, answers
}
