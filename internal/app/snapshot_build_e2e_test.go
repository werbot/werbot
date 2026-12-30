//go:build unix

package app

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/tunnel"
)

// TestE2EBindingDeletedDuringBuild: a binding that is deleted while a build runs, which has
// read it already, is gone with the next build. That one waits for the first: the
// organization has one build at a time.
func TestE2EBindingDeletedDuringBuild(t *testing.T) {
	s := startStack(t)
	box := s.sshReady(t, "box")
	open := consoleAs(t, s, s.gwSSH, "alice+box", s.key)
	sid := s.liveSession(t, "ssh", box)
	time.Sleep(2 * tunnel.SnapshotDebounce) // the snapshot that the pinned host key asks for

	var p supportPolicy
	p.pool = s.pool
	gate := p.gate(t, "org_setting") // read after the bindings
	_, err := s.sys.Exec(t.Context(), "UPDATE resource SET updated_at = now() WHERE id = $1", box)
	require.NoError(t, err)
	gate.reached(t)
	s.unbind(t, box)()
	time.Sleep(3 * tunnel.SnapshotDebounce)
	assert.Equal(t, 1, gate.waiting(t), "builds at once")
	open.echoes("still open")

	gate.open(t)
	_, reason := s.sessionEndOf(t, sid)
	assert.Equal(t, "access_revoked", reason)
	assert.False(t, s.allowed(t, s.key, "alice+box"))
}

// TestBuildEndsWithItsContext: a build that waits for the database ends right after its
// context, wherever it is, and gives its connection back. The next build waits for that.
func TestBuildEndsWithItsContext(t *testing.T) {
	for _, table := range []string{"organization", "team_member", "access_binding", "custom_policy", "org_setting", "mcp_tool_pin", "secret_store"} {
		t.Run(table, func(t *testing.T) {
			s := newSupportPolicy(t)
			gate := s.gate(t, table)
			ctx, cancel := context.WithCancel(s.owner)
			ended := make(chan error, 1)
			go func() {
				_, err := buildSnapshot(ctx, s.snaps, s.f.OrgID, s.f.GatewayID)
				ended <- err
			}()
			gate.reached(t)
			cancelled := time.Now()
			cancel()
			require.ErrorIs(t, <-ended, context.Canceled)
			assert.Less(t, time.Since(cancelled), time.Second)
			require.Eventually(t, func() bool { return s.pool.Stat().AcquiredConns() == 0 && gate.waiting(t) == 0 }, time.Second, 5*time.Millisecond,
				"a connection or a query is left")
			t.Logf("over after %v", time.Since(cancelled))
		})
	}
}
