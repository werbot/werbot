package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// gatedStack is the embedded gateway with moderated_sessions licensed, an
// SSH target and two ssh resources of alice on it: "srv" and "gated" (the
// test gate of the module moderation governs it); dbURL is its database.
func gatedStack(t *testing.T) (s *stack, srv, gated uuid.UUID, dbURL string) {
	t.Helper()
	pool, dbURL := dbtest.New(t)
	s = embeddedStack(t, pool, dbURL, true)
	s.target = sshtest.StartTarget(t, "target-secret", nil)
	local := uuid.MustParse(localPool(t, s.api.gws, 1, 15*time.Second).GetId())
	host, port := hostPort(t, s.target.Addr)
	cfg := &sshv1.Config{Host: host, Port: port, Login: "root", PortForwarding: true}
	srv = s.createResource(t, local, "srv", "ssh", cfg, s.target.Password, true)
	gated = s.createResource(t, local, tgatePrefix, "ssh", cfg, s.target.Password, true)
	s.resourceReady(t, "srv")
	s.resourceReady(t, tgatePrefix)
	storeLicense(t, pool, []string{string(sdk.FeatureModeratedSessions)}, time.Now().AddDate(1, 0, 0))
	require.Eventually(t, func() bool {
		out, _ := s.exec(t, s.gwSSH, "alice+"+tgatePrefix, "scp -t /tmp")
		return out == noTransfer
	}, licenseWait+settle, 200*time.Millisecond, "the license reaches the gateway and the gate governs the resource")
	return s, srv, gated, dbURL
}

// noTransfer is the refusal of a file transfer in a gated session.
const noTransfer = "file transfer is not allowed in this session\r\n"

// TestE2EGatedExecRefused: on a resource a module's session gate governs
// (AddSessionGate through the embedded gateway) a file transfer exec and a
// port forward are refused before the gate is asked and before any
// session; another exec reaches the gate, which cannot show it a wait and
// so refuses it with its text (the session ends gate_denied); the gate's
// session carries no secret. The resource no gate governs runs all of them.
func TestE2EGatedExecRefused(t *testing.T) {
	s, srv, gated, _ := gatedStack(t)
	out, code := s.exec(t, s.gwSSH, "alice+srv", "echo hi")
	require.Equal(t, []any{"hi\n", 0}, []any{out, code}, "positive control: the ungated resource runs")

	admits, sessions := tgateAdmits.Load(), sessionCount(t, s, gated) // execs before the license ran ungated
	out, code = s.exec(t, s.gwSSH, "alice+"+tgatePrefix, "scp -t /tmp")
	assert.Equal(t, []any{noTransfer, 1}, []any{out, code})
	assert.Equal(t, admits, tgateAdmits.Load(), "a restriction refuses before the gate")

	c := s.resourceSSH(t, tgatePrefix+":22")
	_, err := c.Dial("tcp", s.target.EchoAddr)
	oe, ok := errors.AsType[*gossh.OpenChannelError](err)
	require.True(t, ok, "not a channel refusal: %v", err)
	assert.Equal(t, []any{gossh.Prohibited, "port forwarding is not allowed in this session"}, []any{oe.Reason, oe.Message})
	conn, err := s.resourceSSH(t, "srv:22").Dial("tcp", s.target.EchoAddr)
	require.NoError(t, err, "the ungated resource forwards")
	echoPing(t, conn)

	out, code = s.exec(t, s.gwSSH, "alice+"+tgatePrefix, "echo hi")
	assert.Equal(t, []any{tgateWait + "\r\n", 1}, []any{out, code}, "an exec cannot wait: the gate's wait refuses it")
	assert.Equal(t, admits+1, tgateAdmits.Load())
	gs := tgateLast.Load()
	require.NotNil(t, gs)
	assert.Equal(t, []any{gated, sdkgw.KindExec, sdkgw.Secret{}}, []any{gs.Resource.ID, gs.Kind, gs.Secret}, "the gate's session has no secret")
	assert.Equal(t, sessions+1, sessionCount(t, s, gated), "only the exec the gate refused started a session")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var reason string
		require.NoError(c, s.pool.QueryRow(context.Background(), `SELECT coalesce(end_reason, '') FROM session
			WHERE resource_id = $1 ORDER BY started_at DESC LIMIT 1`, gated).Scan(&reason))
		assert.Equal(c, "gate_denied", reason)
	}, settle, 100*time.Millisecond, "the gate's refusal ends it gate_denied")
	assert.Positive(t, sessionCount(t, s, srv))
}
