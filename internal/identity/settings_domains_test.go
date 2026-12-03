package identity

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// domains returns n distinct valid client domains.
func domains(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("d%d.example", i)
	}
	return out
}

// TestSettingsMCPDomains: mcp_allowed_client_domains holds at most 100
// distinct lower-case DNS names (two or more labels of [a-z0-9-], 1–63
// bytes without an edge hyphen, 253 bytes in all); anything else is
// InvalidArgument and changes nothing. A valid list is stored and audited.
func TestSettingsMCPDomains(t *testing.T) {
	svc, pool, _ := newTestService(t)
	seedUser(t, pool, seedOrg(t, pool, "Acme"), "owner", principal.RoleOwner)
	ctx, _ := loginCtx(t, svc, "owner")
	p, _ := principal.Require(ctx)
	path := []string{"mcp_allowed_client_domains"}
	label := strings.Repeat("a", 63)
	longest := label + "." + label + "." + label + "." + strings.Repeat("b", 61) // 253 bytes

	for name, d := range map[string][]string{
		"upper case":      {"Example.com"},
		"leading hyphen":  {"-a.example"},
		"trailing hyphen": {"a-.example"},
		"one label":       {"example"},
		"duplicate":       {"corp.example", "corp.example"},
		"101 domains":     domains(101),
		"empty label":     {"a..example"},
		"trailing dot":    {"example.com."},
		"label of 64":     {strings.Repeat("a", 64) + ".example"},
		"254 bytes":       {longest + "b"},
		"underscore":      {"a_b.example"},
		"empty":           {""},
		"wildcard":        {"*.example"},
		"non-ascii":       {"пример.example"},
		"with port":       {"corp.example:443"},
	} {
		_, err := svc.UpdateSettings(ctx, p, OrgSettings{MCPAllowedClientDomains: d}, path)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
	got, err := svc.Settings(context.Background(), p.OrgID)
	require.NoError(t, err)
	assert.Empty(t, got.MCPAllowedClientDomains, "failed updates change nothing")

	for name, d := range map[string][]string{"100 domains": domains(100), "253 bytes": {longest}, "digits and hyphens": {"a-1.b2.example"}} {
		_, err := svc.UpdateSettings(ctx, p, OrgSettings{MCPAllowedClientDomains: d}, path)
		assert.NoError(t, err, name)
	}

	want := []string{"corp.example", "ai.example"}
	got, err = svc.UpdateSettings(ctx, p, OrgSettings{MCPAllowedClientDomains: want}, path)
	require.NoError(t, err)
	assert.Equal(t, want, got.MCPAllowedClientDomains)
	got, err = svc.Settings(context.Background(), p.OrgID)
	require.NoError(t, err)
	assert.Equal(t, want, got.MCPAllowedClientDomains)
	var fields []any
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT data->'fields' FROM audit_event WHERE action = 'settings.update' ORDER BY created_at DESC LIMIT 1").Scan(&fields))
	assert.Equal(t, []any{"mcp_allowed_client_domains"}, fields)

	h := NewHandler(svc)
	res, err := h.GetSettings(ctx, connect.NewRequest(&werbotv1.GetSettingsRequest{}))
	require.NoError(t, err)
	assert.Equal(t, want, res.Msg.GetSettings().GetMcpAllowedClientDomains())
	upd, err := h.UpdateSettings(ctx, connect.NewRequest(&werbotv1.UpdateSettingsRequest{
		Settings: &werbotv1.OrgSettings{}, UpdateMask: &fieldmaskpb.FieldMask{Paths: path},
	}))
	require.NoError(t, err, "an empty list allows any client")
	assert.Empty(t, upd.Msg.GetSettings().GetMcpAllowedClientDomains())
	got, err = svc.Settings(context.Background(), p.OrgID)
	require.NoError(t, err)
	assert.Empty(t, got.MCPAllowedClientDomains)
}
