package tenancy

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

func init() {
	autos("ResourceService", "ClearCredential", "ClearHostKey", "DeleteResource", "GetResource", "ListResourceTypes", "ListResources")
	// preset_id takes the tenant's preset, a tcp one: its type must match.
	Case("/werbot.v1.ResourceService/CreateResource", AutoWith(`{"name": "t", "type": "tcp", "configJson": "{\"host\": \"10.0.0.1\", \"ports\": [{\"port\": 5432}]}"}`))
	Case("/werbot.v1.ResourceService/UpdateResource", AutoWith(`{"name": "t", "configJson": "{\"host\": \"10.0.0.1\", \"login\": \"root\"}"}`))
	Case("/werbot.v1.ResourceService/SetCredential", AutoWith(`{"kind": "ssh_ca"}`))
	Case("/werbot.v1.ResourceService/ListAccessibleResources", invSealedPool(Auto))

	autos("GatewayService", "CreateJoinToken", "DeleteGateway", "DeleteGatewayInstance", "ListJoinTokens", "RevokeJoinToken")
	Case("/werbot.v1.GatewayService/CreateGateway", AutoWith(`{"name": "t"}`))
	Case("/werbot.v1.GatewayService/ListGateways", invSealedPool(Auto))
	Case("/werbot.v1.GatewayService/UpdateGateway", invSealedPool(Auto))

	public("GatewayEnrollService", "join token or host key", "Enroll")
	public("HostService", "join token or host key", "Enroll", "BeginRenew", "Renew")
	autos("HostService", "ListHosts", "ListJoinTokens", "RevokeHost", "RevokeJoinToken")
	Case("/werbot.v1.HostService/CreateJoinToken", AutoWith(`{"name": "t"}`))

	autos("ResourcePresetService", "DeleteResourcePreset", "ListResourcePresets")
	Case("/werbot.v1.ResourcePresetService/CreateResourcePreset", AutoWith(invPreset("t")))
	Case("/werbot.v1.ResourcePresetService/UpdateResourcePreset", invPresetUpdate)

	// B's CAs exist and its user CA rotates (caOf); A's answers never carry
	// them (caNotB). StartRotation takes the target CA, which B keeps in standby;
	// FinishRotation rotates A's user CA too and forces the finish, so the
	// finish reaches its UPDATE.
	Case("/werbot.v1.CAService/ListCAs", spec{seed: caOf(false), answer: caNotB}.run)
	Case("/werbot.v1.CAService/StartRotation", spec{seed: caOf(false), answer: caNotB, tmpl: fixed(`{"purpose": "target"}`)}.run)
	Case("/werbot.v1.CAService/FinishRotation", spec{seed: caOf(true), answer: caNotB, tmpl: fixed(`{"purpose": "user", "force": true}`)}.run)
}

// invPreset is the template of a tcp preset named name.
func invPreset(name string) string {
	return `{"name": "` + name + `", "baseType": "tcp", "displayName": "t", "defaultPorts": [{"port": 5432}], "category": "databases"}`
}

// invPresetUpdate is AutoWith of an update that keeps the name of A's
// preset: the name of a preset never changes.
func invPresetUpdate(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	var name string
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), "SELECT name FROM resource_preset WHERE id = $1", e.A.Preset).Scan(&name))
	AutoWith(invPreset(name))(t, e, m)
}

// invSealedPool runs fn once A's pool holds a host key the server can open:
// the fixture's key is a placeholder, so a method that reads it would fail
// before its work. The key comes from a pool A's owner creates.
func invSealedPool(fn CaseFunc) CaseFunc {
	return func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		t.Helper()
		gw := werbotv1connect.NewGatewayServiceClient(e.Srv.ClientAs(t, e.A, e.A.Owner), e.Srv.URL)
		res, err := gw.CreateGateway(t.Context(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "sealed"}))
		require.NoError(t, err)
		_, err = e.Srv.Pool.Exec(t.Context(), `UPDATE gateway g SET host_key_ciphertext = s.host_key_ciphertext, host_key_key_id = s.host_key_key_id
			FROM gateway s WHERE s.id = $1 AND g.id = $2`, res.Msg.GetGateway().GetId(), e.A.Pool)
		require.NoError(t, err)
		fn(t, e, m)
	}
}
