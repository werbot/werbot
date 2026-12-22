//go:build upgrade

package upgrade

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// observeDB logs the state an old server could spoil.
func (s *stand) observeDB(t *testing.T, when string) {
	t.Helper()
	for what, query := range map[string]string{
		"sinks (name, enabled, failing since, last error)":   "SELECT name, enabled, failing_since, last_error FROM audit_sink ORDER BY id",
		"provider links (last check, key)":                   "SELECT last_checked_at, key_id FROM user_idp_link",
		"upstream tokens (updated, key)":                     "SELECT updated_at, key_id FROM mcp_upstream_token",
		"orglife.reseal jobs (state, attempt, their errors)": "SELECT state, attempt, errors FROM river_job WHERE kind = 'orglife.reseal' ORDER BY id",
	} {
		t.Logf("OBSERVED %s | %s\n%s", when, what, s.psql(t, query))
	}
}

// logs is what service logged since then ("0": all of its container).
func (s *stand) logs(t *testing.T, service, since string) string {
	t.Helper()
	var out strings.Builder
	require.NoError(t, s.compose(t.Context(), nil, &out, "logs", "--no-color", "--no-log-prefix", "--since", since, service))
	return out.String()
}

// observeLogs logs each kind of warning and error that service logged since then once.
func (s *stand) observeLogs(t *testing.T, service, since string) {
	t.Helper()
	seen := map[string]bool{}
	for line := range strings.Lines(s.logs(t, service, since)) {
		_, entry, ok := strings.Cut(line, "level") // drops the time
		if ok && (strings.Contains(entry, "WARN") || strings.Contains(entry, "ERROR")) && !seen[entry] {
			seen[entry] = true
			t.Logf("OBSERVED log of the old release | level%s", strings.TrimSpace(entry))
		}
	}
}

// requireMovedUnreadable checks how the old release on service fails on moved
// secrets: listed and issued, the answers of ListGateways and IssueUserCert,
// are internal errors, and its log names the cause, also for the credential
// of the command that its gateway was asked to run.
func (s *stand) requireMovedUnreadable(t *testing.T, service string, listed, issued error) {
	t.Helper()
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(listed), "ListGateways: %v", listed)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(issued), "IssueUserCert: %v", issued)
	for _, failed := range []string{"GatewayService/ListGateways", "CertService/IssueUserCert", "tunnel: reveal credential"} {
		s.requireLogged(t, service, failed, "unknown key id")
	}
}

// requireLogged waits until the container of service has logged one line with
// all of parts.
func (s *stand) requireLogged(t *testing.T, service string, parts ...string) {
	t.Helper()
	require.NoError(t, Poll(30*time.Second, func(context.Context) error {
		for line := range strings.Lines(s.logs(t, service, "0")) {
			if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(line, p) }) {
				return nil
			}
		}
		return fmt.Errorf("%s logged no line with %q", service, parts)
	}))
}

// requireNoSecretLogged looks for each secret in the logs of all containers.
func (s *stand) requireNoSecretLogged(t *testing.T, secrets ...string) {
	t.Helper()
	var out strings.Builder
	require.NoError(t, s.compose(t.Context(), nil, &out, "logs", "--no-color", "werbot", "server2", "gateway", "newgateway"))
	require.NotEmpty(t, out.String())
	for i, secret := range secrets {
		require.NotEmpty(t, secret)
		assert.False(t, strings.Contains(out.String(), secret), "secret %d of the list is in a log", i)
	}
}
