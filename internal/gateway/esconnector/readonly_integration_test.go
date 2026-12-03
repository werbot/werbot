package esconnector

import (
	"encoding/json"
	"testing"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
)

// TestReadonlyIntegration checks the stand's Elasticsearch 9 accounts
// (WERBOT_TEST_ES; standAccounts creates them): werbot_agent (role
// werbot_read) and an API key with read-only role descriptors are ok;
// werbot_app (superuser) in the agent_readonly slot and the elastic user's
// key without descriptors (its owner's privileges) are has_write.
func TestReadonlyIntegration(t *testing.T) {
	base := esStand(t)
	ownerKey := standAccounts(t, base)
	var ro struct{ Encoded string }
	if err := json.Unmarshal(admin(t, base, "POST", "/_security/api_key",
		`{"name":"werbot-test-ro","role_descriptors":{"ro":{"cluster":["monitor"],"indices":[{"names":["*"],"privileges":["read"]}]}}}`), &ro); err != nil {
		t.Fatal(err)
	}
	key := func(v string) gateway.Secret {
		return gateway.Secret{Kind: string(connector.CredentialAPIKey), Value: []byte(v)}
	}
	pw := passwordSecret(standPassword)
	cases := []struct {
		name, agentUser string
		secret          gateway.Secret
		want            string
	}{
		{"agent user", standAgent, pw, gateway.ReadonlyOK},
		{"app user", standApp, pw, gateway.ReadonlyHasWrite},
		{"read-only key", "", key(ro.Encoded), gateway.ReadonlyOK},
		{"owner key", "", key(ownerKey), gateway.ReadonlyHasWrite},
	}
	for _, c := range cases {
		r := resourceOf(t, base, func(cfg *elasticsearchv1.Config) { cfg.Username, cfg.AgentUsername = standApp, c.agentUser })
		status, detail := Connector{}.CheckReadonly(t.Context(), r, gateway.Secret{}, c.secret, tcpDial)
		if status != c.want {
			t.Errorf("%s: got %s %q, want %s", c.name, status, detail, c.want)
		}
	}
}
