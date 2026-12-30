package gateway

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// A slot comes back exactly once when the panic is where it changes hands: in the report of a
// refusal, which freed it, and before the goroutine of a remote forward has the session.
func TestPanicWhereASlotChangesHands(t *testing.T) {
	for name, tc := range map[string]struct {
		login string
		do    func(t *testing.T, e *sshEnv, tr *traps, c *gossh.Client)
		ends  []string
	}{
		"refused": {"alice+nothere", func(t *testing.T, e *sshEnv, _ *traps, c *gossh.Client) {
			e.p.denials = nil
			require.Error(t, startShell(t, c))
		}, nil},
		"remote forward": {"alice+flood", func(_ *testing.T, _ *sshEnv, tr *traps, c *gossh.Client) {
			tr.forward.set.Store(true)
			_, _, _ = c.SendRequest(tcpipForward, true, gossh.Marshal(fwdMsg{"127.0.0.1", 8091}))
		}, []string{"error"}},
	} {
		t.Run(name, func(t *testing.T) {
			e, tr, _ := recoverEnv(t, "flood")
			other := e.client(t, "alice+flood")
			waits := e.opened(t, func() { startCommand(t, other, false, "wait") })
			c := e.client(t, tc.login)
			tc.do(t, e, tr, c)
			over := make(chan struct{})
			go func() { _ = c.Wait(); close(over) }()
			select {
			case <-over:
			case <-time.After(5 * time.Second):
				t.Fatal("the connection is still open")
			}
			require.Eventually(t, func() bool { return e.p.active.used() <= 1 }, 5*time.Second, 5*time.Millisecond)
			time.Sleep(100 * time.Millisecond) // a second release comes after the first
			require.Equal(t, 1, e.p.active.used(), "the slot of the other connection")
			require.Equal(t, []uuid.UUID{waits}, e.p.active.ids())
			require.Equal(t, tc.ends, e.endReasons())
			require.Contains(t, scrape(t, e.reg), panicsTotal+"1\n")
		})
	}
}
