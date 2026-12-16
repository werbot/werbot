package config_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/safehttp"
)

// TestConfigSafeHTTPAllow: WERBOT_SAFEHTTP_ALLOW is empty by default (no
// address allowed), takes comma-separated CIDRs, addresses and host names,
// and an invalid entry fails the start with an error naming the variable.
func TestConfigSafeHTTPAllow(t *testing.T) {
	c, err := config.Load(base(nil))
	require.NoError(t, err)
	assert.Zero(t, c.SafeHTTPAllow, "empty by default")

	c, err = config.Load(base(map[string]string{"WERBOT_SAFEHTTP_ALLOW": " 10.20.0.0/16, Jira.Corp.example ,fd00::/8,192.168.1.7,fd00::5,servicenow"}))
	require.NoError(t, err)
	assert.Equal(t, safehttp.Allow{
		Prefixes: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("fd00::/8"),
			netip.MustParsePrefix("192.168.1.7/32"), netip.MustParsePrefix("fd00::5/128")},
		Hosts: []string{"jira.corp.example", "servicenow"},
	}, c.SafeHTTPAllow)

	for _, bad := range []string{"10.0.0.0/33", "https://jira.corp.example", "jira.corp.example:8443", "*.corp.example", "a,,b", "a,",
		"-jira.corp", "jira..corp", "fe80::1%en0", "jira corp"} {
		_, err := config.Load(base(map[string]string{"WERBOT_SAFEHTTP_ALLOW": bad}))
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "WERBOT_SAFEHTTP_ALLOW", bad)
	}
}
