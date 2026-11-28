package policy

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	_ "github.com/werbot/werbot/internal/connector/mysql" // a type recorded as querylog
)

// TestAgentBaselineCoversMySQL: the agent baseline forbids mysql.connect and
// mysql.query without a verified agent_readonly credential, and db_read covers
// mysql.query.
func TestAgentBaselineCoversMySQL(t *testing.T) {
	myID := uuid.MustParse("019a0000-0000-7000-8000-0000000000f2")
	snap := func(readonly bool) Snapshot {
		s := agentSnap()
		s.Resources = append(s.Resources, SnapshotResource{ID: myID, Name: "my", Type: "mysql", AgentReadonly: readonly, Database: "app"})
		s.Bindings[0].ResourceIDs = []uuid.UUID{resID, myID}
		return s
	}
	connect := agentConnect()
	connect.ResourceID, connect.Action, connect.Port = myID, "mysql.connect", 3306
	query := agentQuery("read")
	query.ResourceID, query.Action = myID, "mysql.query"

	for name, r := range map[string]Request{"connect": connect, "query": query} {
		d := authorize(t, snap(false), r)
		assert.False(t, d.Allow, name)
		assert.Contains(t, d.Reasons, "agent:baseline:db_readonly", name)
	}
	d := authorize(t, snap(true), connect)
	assert.True(t, d.Allow, "%v", d.Reasons)
	assert.Contains(t, d.Reasons, "agent:baseline:db_connect")
	d = authorize(t, snap(true), query)
	assert.True(t, d.Allow, "%v", d.Reasons)
	assert.Contains(t, d.Reasons, "agent:baseline:db_read")
	assert.False(t, authorize(t, snap(true), func() Request { w := query; w.Classes = []string{"write"}; return w }()).Allow)
}
