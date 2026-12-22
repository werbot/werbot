package inventory_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/inventory"
)

func (h healthEnv) reportCheck(t *testing.T, inst uuid.UUID, version string, warnings []string, age time.Duration) {
	t.Helper()
	require.NoError(t, h.svc.ReportHealth(h.ctx, h.org, inst, []inventory.Health{
		{ResourceID: h.res.ID, OK: true, CheckedAt: time.Now().Add(-age), Warnings: warnings, Version: version}}))
}

// The warnings and the version of a resource check come from the freshest row
// of an online instance, in Get, List and the API; a report without them (an
// older gateway, a type without a check) reads as empty.
func TestReportHealthWarnings(t *testing.T) {
	h := healthSetup(t, 2)
	api := inventory.NewHandler(h.svc, newFakeCreds(), nil, nil, nil)
	read := func() (inventory.HealthStatus, *werbotv1.ResourceHealth) {
		t.Helper()
		got, err := api.GetResource(h.ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: h.res.ID.String()}))
		require.NoError(t, err)
		return h.state(t), got.Msg.GetResource().GetHealth()
	}
	assert.Empty(t, h.state(t).Warnings, "no report")

	h.reportCheck(t, h.inst[0], "v1.35.2", []string{"excess:bind", "legacy_token"}, 20*time.Second)
	st, msg := read()
	assert.Equal(t, []string{"excess:bind", "legacy_token"}, st.Warnings)
	assert.Equal(t, "v1.35.2", st.Version)
	assert.Equal(t, st.Warnings, msg.GetWarnings())
	assert.Equal(t, "v1.35.2", msg.GetVersion())

	h.reportCheck(t, h.inst[1], "v1.36.1", []string{"legacy_impersonation"}, 10*time.Second)
	st, _ = read()
	assert.Equal(t, []string{"legacy_impersonation"}, st.Warnings, "the fresher instance")
	assert.Equal(t, "v1.36.1", st.Version)

	_, err := h.pool.Exec(context.Background(), "UPDATE gateway_instance SET last_seen_at = now() - interval '2 minutes' WHERE id = $1", h.inst[1])
	require.NoError(t, err)
	st, _ = read()
	assert.Equal(t, "v1.35.2", st.Version, "an offline instance does not count")

	h.report(t, h.inst[0], true, "", 0)
	st, msg = read()
	assert.Empty(t, st.Warnings, "a report without a check")
	assert.Empty(t, st.Version)
	assert.Empty(t, msg.GetWarnings())
}

// The gateway is not trusted with the values of a check: the server keeps at
// most 16 warnings and 64 bytes of each value, valid UTF-8 without control
// characters; a bad value never costs the other results of the report.
func TestReportHealthWarningsBounded(t *testing.T) {
	h := healthSetup(t, 1)
	other, err := h.svc.Create(h.ctx, h.org, inventory.CreateInput{Name: "web2", Type: "ssh", Config: sshCfg("h2"), GatewayID: &h.gwPool.ID})
	require.NoError(t, err)

	many := []string{"", "\x00\n\t", "a\x00b\nc\x7fd\u0085e", "x\xff\xfey", "a" + strings.Repeat("é", 40),
		"r\u202el\u2066 z\u200bw\u2028s\ufeff."}
	for i := range 40 {
		many = append(many, "excess:"+strings.Repeat("w", i))
	}
	require.NoError(t, h.svc.ReportHealth(h.ctx, h.org, h.inst[0], []inventory.Health{
		{ResourceID: h.res.ID, OK: true, CheckedAt: time.Now(), Warnings: many, Version: "v1\x00\n" + strings.Repeat("9", 100)},
		{ResourceID: other.ID, OK: true, CheckedAt: time.Now()}}))

	r, err := h.svc.Get(h.ctx, h.org, h.res.ID)
	require.NoError(t, err)
	st := r.Health
	require.Len(t, st.Warnings, 16)
	assert.Equal(t, []string{"ab cd e", "xy", "a" + strings.Repeat("é", 31), "rl zw s."}, st.Warnings[:4], "only printable characters; white space is a space")
	for _, w := range st.Warnings {
		assert.LessOrEqual(t, len(w), 64)
		assert.True(t, utf8.ValidString(w))
	}
	assert.Equal(t, "v1 "+strings.Repeat("9", 61), st.Version)

	got, err := h.svc.Get(h.ctx, h.org, other.ID)
	require.NoError(t, err)
	assert.Equal(t, inventory.HealthHealthy, got.Health.State, "the other result of the report is stored")
}

// Every stored text of a report is cleaned the same way, each with its own
// length: a NUL in one probe error or readonly detail never costs the other
// results of the report.
func TestReportHealthCleansEveryText(t *testing.T) {
	h := readonlySetup(t)
	other, err := h.svc.Create(h.ctx, h.org, inventory.CreateInput{Name: "web2", Type: "ssh", Config: sshCfg("h2"), GatewayID: &h.gwPool.ID})
	require.NoError(t, err)

	require.NoError(t, h.svc.ReportHealth(h.ctx, h.org, h.inst[0], []inventory.Health{
		{ResourceID: h.res.ID, Error: "dial\x00:\r\n\t\u202erefused" + strings.Repeat("e", 600), CheckedAt: time.Now(),
			AgentReadonlyStatus: "error", AgentReadonlyDetail: "no\x00 grant\u200b" + strings.Repeat("d", 600),
			AgentReadonlyVersion: h.version(t), AgentReadonlyCheckedAt: time.Now()},
		{ResourceID: other.ID, OK: true, CheckedAt: time.Now()}}))

	r, err := h.svc.Get(h.ctx, h.org, h.res.ID)
	require.NoError(t, err)
	assert.Equal(t, "dial:   refused"+strings.Repeat("e", 497), r.Health.Error, "the words stay apart")
	assert.Equal(t, "no grant"+strings.Repeat("d", 504), r.AgentReadonlyDetail)
	got, err := h.svc.Get(h.ctx, h.org, other.ID)
	require.NoError(t, err)
	assert.Equal(t, inventory.HealthHealthy, got.Health.State, "the other result of the report is stored")
}
