package sdk

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A claims mapping stored by the OIDC settings (idp_oidc.claims_mapping)
// reads into ClaimMapping and writes back unchanged.
func TestClaimMappingJSON(t *testing.T) {
	stored := `[{"claim":"groups","regex":"ops","team_id":"6f1c1c52-8f0e-4c55-9c3e-0f3e1c5b9a10"},{"claim":"dept","regex":"sec|it","role":"admin"}]`
	var rules []ClaimMapping
	require.NoError(t, json.Unmarshal([]byte(stored), &rules))
	require.Len(t, rules, 2)
	require.NotNil(t, rules[0].TeamID)
	assert.Equal(t, "6f1c1c52-8f0e-4c55-9c3e-0f3e1c5b9a10", rules[0].TeamID.String())
	assert.Empty(t, rules[0].Role)
	assert.Nil(t, rules[1].TeamID)
	assert.Equal(t, "admin", rules[1].Role)

	out, err := json.Marshal(rules)
	require.NoError(t, err)
	assert.Equal(t, stored, string(out), "team_id and role are left out when empty")
}
