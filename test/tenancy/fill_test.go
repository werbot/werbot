package tenancy

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// TestRequestFillsIDs: requests carry the tenant's ids in top-level and
// nested id fields, a oneof id only when the template chose it, a template
// value without an id in the map stays, and an id field without either fails.
func TestRequestFillsIDs(t *testing.T) {
	tn := werbottest.Tenant{Resource: uuid.New(), CommandRule: uuid.New(), AuditSink: uuid.New(), Member: uuid.New(), Agent: uuid.New(),
		Team: uuid.New()}
	ids, ms := idMap(tn), methods()
	get := func(p, tmpl, path string) string {
		t.Helper()
		v := protoreflect.ValueOfMessage(request(t, ms[p], tmpl, ids))
		for name := range strings.SplitSeq(path, ".") {
			msg := v.Message()
			v = msg.Get(msg.Descriptor().Fields().ByName(protoreflect.Name(name)))
		}
		if l, ok := v.Interface().(protoreflect.List); ok {
			return l.Get(0).String()
		}
		return v.String()
	}
	assert.Equal(t, tn.Resource.String(), get("/werbot.v1.ResourceService/GetResource", "", "id"))
	assert.Equal(t, tn.CommandRule.String(), get("/werbot.v1.PolicyService/UpdateCommandRule", "", "id"), "PolicyService by method")
	assert.Equal(t, tn.Resource.String(), get("/werbot.v1.PolicyService/UpdateCommandRule", "", "resource_selector.resource_ids"))
	assert.Equal(t, tn.AuditSink.String(), get("/werbot.v1.AuditSinkService/Update", "", "sink.id"))
	assert.Equal(t, tn.Resource.String(), get("/werbot.v1.AuditService/ListEvents", "", "target_id"), "the method's key wins")
	assert.Equal(t, tn.Member.String(), get("/werbot.v1.AccessRequestService/ListGrants", "", "user_id"), "an optional field")
	const testCommand = "/werbot.v1.PolicyService/TestCommand"
	assert.Empty(t, get(testCommand, "", "user_id"), "a oneof the template did not choose")
	assert.Empty(t, get(testCommand, "", "agent_id"))
	assert.Equal(t, tn.Member.String(), get(testCommand, `{"userId": ""}`, "user_id"))
	assert.Empty(t, get(testCommand, `{"userId": ""}`, "agent_id"))
	const idp = "/werbot.v1.IdentityProviderService/CreateIdentityProvider"
	assert.Equal(t, "werbot", get(idp, `{"clientId": "werbot"}`, "client_id"), "a template value without an id")
	claims := request(t, ms[idp], `{"clientId": "werbot", "claimsMapping": [{"claim": "g", "teamId": ""}, {"claim": "r", "role": "admin"}]}`, ids)
	l := claims.Get(ms[idp].Input().Fields().ByName("claims_mapping")).List()
	assert.Equal(t, tn.Team.String(), l.Get(0).Message().Get(l.Get(0).Message().Descriptor().Fields().ByName("team_id")).String(),
		"a oneof the template chose in a list")
	assert.False(t, l.Get(1).Message().Has(l.Get(1).Message().Descriptor().Fields().ByName("team_id")), "the other member stays")
	err := fill(dynamicpb.NewMessage(ms[idp].Input()), ms[idp], ids, true)
	assert.EqualError(t, err, "tenancy: no id for "+idp+" field werbot.v1.CreateIdentityProviderRequest.client_id")
}

// probeFile is a service whose request has a oneof of two messages with ids;
// werbot.v1 has none, a module API may.
const probeFile = `name: "tenancy_probe.proto" package: "tenancyprobe" syntax: "proto3"
message_type { name: "Inner" field { name: "id" number: 1 type: TYPE_STRING label: LABEL_OPTIONAL } }
message_type { name: "Req" oneof_decl { name: "target" }
	field { name: "inner" number: 1 type: TYPE_MESSAGE type_name: ".tenancyprobe.Inner" label: LABEL_OPTIONAL oneof_index: 0 }
	field { name: "other" number: 2 type: TYPE_MESSAGE type_name: ".tenancyprobe.Inner" label: LABEL_OPTIONAL oneof_index: 0 } }
service { name: "ProbeService" method { name: "Get" input_type: ".tenancyprobe.Req" output_type: ".tenancyprobe.Inner" } }`

// TestFillNestedOneof: a message of a oneof is filled only when the
// template chose it, and then only that member.
func TestFillNestedOneof(t *testing.T) {
	var fdp descriptorpb.FileDescriptorProto
	require.NoError(t, prototext.Unmarshal([]byte(probeFile), &fdp))
	fd, err := protodesc.NewFile(&fdp, nil)
	require.NoError(t, err)
	m := fd.Services().Get(0).Methods().Get(0)
	id := uuid.New()
	ids := map[string]uuid.UUID{"ProbeService.id": id}
	inner, other := m.Input().Fields().ByName("inner"), m.Input().Fields().ByName("other")

	req := request(t, m, "", ids)
	assert.False(t, req.Has(inner), "a oneof the template did not choose")
	assert.False(t, req.Has(other))
	req = request(t, m, `{"inner": {}}`, ids)
	require.True(t, req.Has(inner))
	assert.Equal(t, id.String(), req.Get(inner).Message().Get(inner.Message().Fields().ByName("id")).String())
	assert.False(t, req.Has(other))
}
