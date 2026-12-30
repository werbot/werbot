//go:build install

package install

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// second is the other server of the tests that move a gateway: server2 and postgres2 of the override, so
// its own database and its own CA. It starts for the first test that asks and goes down with the stand.
type second struct {
	once sync.Once
	st   *stand
	err  error
}

// freePorts returns two ports that nothing listens on; both are held until both are found.
func freePorts() (a, b string, err error) {
	var ports [2]string
	for i := range ports {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", "", err
		}
		defer func() { _ = ln.Close() }()
		_, ports[i], _ = net.SplitHostPort(ln.Addr().String())
	}
	return ports[0], ports[1], nil
}

// otherServer is the second server with alice's session on it, started once for all tests.
func (s *stand) otherServer(t testing.TB) *stand {
	t.Helper()
	s.other.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), upMax)
		defer cancel()
		if out, err := s.compose(ctx, "up", "-d", "--wait", "postgres2", "server2"); err != nil {
			logs, _ := s.compose(ctx, "logs", "--no-color", "--tail", "40", "server2")
			s.other.err = fmt.Errorf("compose up server2: %w\n%s\n%s", err, out, logs)
			return
		}
		o := &stand{port: s.port2, repo: s.repo}
		if s.other.err = o.setup(ctx); s.other.err == nil {
			s.other.st = o
		}
	})
	require.NoError(t, s.other.err)
	return s.other.st
}

// reach opens the way from the machine to the second server: its web port on the same number as on the
// host and its tunnel port 8445, both through socat on the machine's loopback.
func (m *machine) reach(o *stand) {
	m.t.Helper()
	for _, p := range [][2]string{{o.port, "8080"}, {"8445", "8445"}} {
		m.start("socat TCP-LISTEN:" + p[0] + ",bind=127.0.0.1,fork,reuseaddr TCP:server2:" + p[1])
	}
	within(m.t, bootMax, "the second server answers on the machine's loopback", func() error {
		if _, code := m.run("curl -fsS -o /dev/null " + o.url() + "/install.sh"); code != 0 {
			return fmt.Errorf("curl exit %d", code)
		}
		return nil
	})
}

// gatewayState is the state file of the gateway: its identity (the CA and the address of its server).
const gatewayState = "/var/lib/werbot/gateway/gateway.json"

// mainPID is the process of the gateway unit; it changes when the unit restarts.
func (m *machine) mainPID() string {
	m.t.Helper()
	return strings.TrimSpace(m.sh("systemctl show -p MainPID --value werbot-gateway"))
}
