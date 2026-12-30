package mysqlconnector

import (
	"bufio"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// TestUnansweredIntegration: a statement that runs when its session ends has
// one line. The gateway waits for the reply of a client that left; a reply
// that never comes is told as such.
func TestUnansweredIntegration(t *testing.T) {
	const running = "SELECT COUNT(*) FROM information_schema.processlist WHERE info LIKE 'SELECT SLEEP(2)%'"
	eachStand(t, func(t *testing.T, d standDB) {
		root := d.root(t)
		for name, tc := range map[string]struct {
			end  func(g *gwServer, leave func())
			want string
		}{
			"client leaves": {func(_ *gwServer, leave func()) { leave() }, ""},
			"session ended": {func(g *gwServer, _ func()) { g.stop() }, dbproxy.NoReply},
		} {
			t.Run(name, func(t *testing.T) {
				g := listenGW(t, d.config(t, "werbot"), passwordSecret(standPassword), gateway.SessionHooks{})
				c, err := g.connect(t)
				require.NoError(t, err)
				go func() { _, _ = c.Execute("SELECT SLEEP(2)") }()
				require.Eventually(t, func() bool { return value(t, root, running) == "1" }, 10*time.Second, 20*time.Millisecond)
				tc.end(g, func() { _ = c.Conn.Conn.Close() })
				select {
				case <-g.errs:
				case <-time.After(10 * time.Second):
					t.Fatal("the session did not end")
				}
				es := g.rec.Entries()
				last := es[len(es)-1]
				require.Equal(t, []string{"SELECT SLEEP(2)", "allow", tc.want}, []string{last.Text, last.Decision, last.Error})
				require.Positive(t, last.DurationUS)
				require.Eventually(t, func() bool { return value(t, root, running) == "0" }, 10*time.Second, 20*time.Millisecond)
			})
		}
	})
}

// gone is the stream of a client that left.
type gone struct{}

func (gone) Write([]byte) (int, error) { return 0, io.EOF }

// TestUnansweredOrUnsent: a line tells of a missing reply only when the
// gateway did not get it whole, not when the client did not.
func TestUnansweredOrUnsent(t *testing.T) {
	const ok = "\x07\x00\x00\x01\x00\x01\x00\x02\x00\x00\x00"
	for reply, want := range map[string]string{ok: "", ok[:8]: dbproxy.NoReply, "": dbproxy.NoReply} {
		rec := &connectortest.MemRecording{}
		s := &gateway.Session{Recording: rec}
		c := &session{s: s, g: dbproxy.NewGuard(s, gateway.SessionHooks{}, dbproxy.GuardConfig{Type: "mysql"})}
		info, err := relay(bufio.NewWriter(gone{}), bufio.NewReader(strings.NewReader(reply)), respResult, false, nil, nil)
		require.Error(t, err, "it ends the session")
		c.logReply(dbproxy.Entry{Kind: "query", Text: "insert into t values (1)", Decision: "allow"}, info, err, time.Now())
		c.g.Close()
		require.Equal(t, want, rec.Entries()[0].Error, "%q", reply)
	}
}
