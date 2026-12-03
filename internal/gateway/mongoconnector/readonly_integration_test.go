package mongoconnector

import (
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/werbot/werbot/internal/gateway"
)

// TestReadonlyIntegration checks the stand's MongoDB 8 accounts
// (WERBOT_TEST_MONGO, deploy/e2e/databases/README.md): agent
// (readAnyDatabase) is ok, app (root) in the agent_readonly slot is has_write.
func TestReadonlyIntegration(t *testing.T) {
	for agent, want := range map[string]string{"agent": gateway.ReadonlyOK, "app": gateway.ReadonlyHasWrite} {
		cfg := standConfig(t)
		cfg.AgentUsername = agent
		raw, err := protojson.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		r := gateway.Resource{Name: "stand", Type: "mongodb", Config: raw}
		status, detail := Connector{}.CheckReadonly(t.Context(), r, gateway.Secret{}, passwordSecret(standPassword), tcpDial)
		if status != want {
			t.Errorf("%s: got %s %q, want %s", agent, status, detail, want)
		}
	}
}
