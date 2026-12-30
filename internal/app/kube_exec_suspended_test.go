package app

import (
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

// A command that an administrator terminates ends although its client is suspended.
// On the https front the gateway closes the connection of the command and the session
// goes on; behind werbot connect it stops waiting for the client after 10 s, which ends
// that session too.
func TestKubeExecTerminatedSuspended(t *testing.T) {
	k := startKubeExec(t)
	for _, tc := range []struct {
		name    string
		address *string // of the gateway
		client  func(*testing.T) *rest.Config
		within  time.Duration
		parents int // open afterwards
	}{
		{"front", &k.fronts[0], k.front, 20 * time.Second, 1},
		{"werbot connect", &k.gwSSH, k.connected, 20 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, address := startCutProxy(t, *tc.address), *tc.address
			*tc.address = proxy.addr
			defer func() { *tc.address = address }()
			cfg := tc.client(t)
			go func() {
				_ = kubectlExec(t, cfg, "WebSocket", remotecommand.StreamOptions{Stdout: io.Discard}, "flood")
			}()
			c := k.child(t, false)
			proxy.suspended.Store(true)
			k.floodStill(t)
			require.NoError(t, k.terminate(t, c.id, "done"))
			require.Eventually(t, func() bool {
				return k.count(t, "SELECT count(*) FROM session WHERE id = $1 AND ended_at IS NULL", c.id) == 0 &&
					k.count(t, "SELECT count(*) FROM session WHERE id = $1 AND ended_at IS NULL", c.parent) == tc.parents
			}, tc.within, 100*time.Millisecond, "still open")
			k.requireEndedAs(t, c.id, "terminated")
			assert.True(t, proxy.suspended.Load(), "the client did nothing")
		})
	}
}
