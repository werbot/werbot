package tenancy

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Usage: the owner and the agent of each side are active today, and A's
// answer names A's alone.
func init() {
	Case("/werbot.v1.UsageService/GetUsage", spec{seed: activeToday, answer: onlyA}.run)
}

func activeToday(t testing.TB, e Env, tn werbottest.Tenant, _ bool) map[string]uuid.UUID {
	t.Helper()
	_, err := e.Srv.Pool.Exec(t.Context(), `INSERT INTO usage_daily (org_id, day, kind, subject_id)
		VALUES ($1, (now() AT TIME ZONE 'utc')::date, 'human', $2), ($1, (now() AT TIME ZONE 'utc')::date, 'agent', $3)
		ON CONFLICT DO NOTHING`, tn.ID, tn.Owner, tn.Agent)
	require.NoError(t, err)
	return nil
}

func onlyA(t testing.TB, e Env, body string) {
	t.Helper()
	res := &werbotv1.GetUsageResponse{}
	require.NoError(t, protojson.Unmarshal([]byte(body), res))
	var ids []string
	for _, s := range res.GetSubjects() {
		ids = append(ids, s.GetId())
	}
	assert.Equal(t, []string{e.A.Owner.String(), e.A.Agent.String()}, ids)
	assert.Equal(t, int64(1), res.GetHumans())
	assert.Equal(t, int64(1), res.GetAgents())
}
