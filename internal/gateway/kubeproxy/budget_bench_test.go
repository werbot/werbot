package kubeproxy_test

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// BenchmarkExecCopy is a big copy out of a pod and into it over SPDY, whose frames the
// gateway counts on the way.
func BenchmarkExecCopy(b *testing.B) {
	const size = 256 << 20
	noNewGoroutines(b)
	e := newEnv(b, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: kubetest.Exec(func(_ context.Context, c *kubetest.Command) error {
		if c.Stdin != nil {
			_, err := io.CopyN(io.Discard, c.Stdin, size)
			return err
		}
		return write(c, size)
	})}})
	g := e.relay(b)
	for name, streams := range map[string]func() remotecommand.StreamOptions{
		"out": func() remotecommand.StreamOptions { return remotecommand.StreamOptions{Stdout: io.Discard} },
		"in": func() remotecommand.StreamOptions {
			return remotecommand.StreamOptions{Stdin: io.LimitReader(endless{}, size), Stdout: io.Discard}
		},
	} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(size)
			b.ReportAllocs()
			for b.Loop() {
				require.NoError(b, g.exec(b, "SPDY", streams(), "copy"))
			}
		})
	}
}
