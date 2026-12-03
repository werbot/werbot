package policy

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	_ "github.com/werbot/werbot/internal/connector/elasticsearch" // types recorded as querylog
	_ "github.com/werbot/werbot/internal/connector/mongodb"
	_ "github.com/werbot/werbot/internal/connector/redis"
)

// TestAgentBaselineCoversNoSQL: the agent baseline forbids <type>.connect and
// <type>.query without a verified agent_readonly credential, and db_read
// covers <type>.query, for redis, mongodb and elasticsearch.
func TestAgentBaselineCoversNoSQL(t *testing.T) {
	for typ, port := range map[string]uint16{"redis": 6379, "mongodb": 27017, "elasticsearch": 9200} {
		id := uuid.New()
		snap := func(readonly bool) Snapshot {
			s := agentSnap()
			s.Resources = append(s.Resources, SnapshotResource{ID: id, Name: typ, Type: typ, AgentReadonly: readonly, Database: "app"})
			s.Bindings[0].ResourceIDs = []uuid.UUID{resID, id}
			return s
		}
		connect := agentConnect()
		connect.ResourceID, connect.Action, connect.Port = id, typ+".connect", port
		query := agentQuery("read")
		query.ResourceID, query.Action = id, typ+".query"

		for name, r := range map[string]Request{"connect": connect, "query": query} {
			d := authorize(t, snap(false), r)
			assert.False(t, d.Allow, typ+" "+name)
			assert.Contains(t, d.Reasons, "agent:baseline:db_readonly", typ+" "+name)
		}
		d := authorize(t, snap(true), connect)
		assert.True(t, d.Allow, "%s %v", typ, d.Reasons)
		assert.Contains(t, d.Reasons, "agent:baseline:db_connect", typ)
		d = authorize(t, snap(true), query)
		assert.True(t, d.Allow, "%s %v", typ, d.Reasons)
		assert.Contains(t, d.Reasons, "agent:baseline:db_read", typ)
		w := query
		w.Classes = []string{"write"}
		assert.False(t, authorize(t, snap(true), w).Allow, typ)
	}
}
