package kubeproxy_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// The connection to the cluster may break before the Done of the child tells that the
// session ended, at any moment of a command: the client and the journal name the end of
// the session all the same. Without such an end they blame the cluster, also when the
// session ends right after.
func TestExecBrokenConnection(t *testing.T) {
	const closed, unavailable, broke = "werbot: session closed: access revoked", "werbot: kubernetes API unavailable", "the stream of the cluster broke"
	for name, c := range map[string]struct {
		moment     string // when the connection breaks
		ends       bool   // the session, before it
		told, line string
	}{
		"dial, session ends":    {"dial", true, closed, closed},
		"dial, cluster gone":    {"dial", false, unavailable, unavailable},
		"request, session ends": {"request", true, closed, closed},
		"request, cluster gone": {"request", false, unavailable, unavailable},
		"running, session ends": {"running", true, closed, closed},
		"running, cluster gone": {"running", false, "werbot: " + broke, "truncated: " + broke},
	} {
		t.Run(name, func(t *testing.T) {
			for protocol := range protocols {
				var e *execEnv
				endSession := func() {
					if c.ends {
						e.kids.opened()[0].cut(reason("access_revoked"))
					}
				}
				at := func(moment string) {
					if moment == c.moment {
						endSession()
						e.up.cut()
					}
				}
				pod := kubetest.Exec(func(ctx context.Context, _ *kubetest.Command) error {
					at("running")
					<-ctx.Done()
					return ctx.Err()
				})
				e = newExecEnvOf(t, (*execEnv).overTLS, func(w http.ResponseWriter, r *http.Request) {
					at("request")
					pod(w, r)
				})
				e.kids.late = true
				if !c.ends {
					e.kids.atEnd = reason("access_revoked")
				}
				dial := e.up.dial
				e.up.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
					if c.moment != "dial" {
						return dial(ctx, network, address)
					}
					endSession()
					return nil, net.ErrClosed
				}
				done := make(chan error, 1)
				go func() {
					done <- e.at.stream(t, protocol, execPath, command("run"), remotecommand.StreamOptions{Stdout: io.Discard})
				}()
				require.EqualError(t, wait(t, done, 10*time.Second), c.told, protocol)
				require.Equal(t, c.line, e.lines(t, 1)[0].Error, protocol)
				_, err := e.kids.only(t).end(t)
				require.Error(t, err, protocol)
			}
		})
	}
}
