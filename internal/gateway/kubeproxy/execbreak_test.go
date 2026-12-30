package kubeproxy_test

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// statusFirst is a cluster that sends 32 KiB of output and how the command ended, and does
// then what goes on names. The connection is over when that returns. Its first stream is
// the output and its last one, of n, the status.
func statusFirst(n int, end error, goesOn func(c net.Conn)) http.HandlerFunc {
	return rawCluster(switched, func(_ *http.Request, c net.Conn) {
		answers(nil, c, n)
		go io.Copy(io.Discard, c) //nolint:errcheck // else its own close would drop what it sent
		status := kubeproxy.StatusOf(end)
		_, _ = c.Write(slices.Concat(frame(1, 32<<10), pattern(32<<10), frame(uint32(2*n-1), flagFin|uint32(len(status)), status...))) //nolint:gosec // short
		goesOn(c)
	})
}

const lateOutput = 100 * time.Millisecond

// A command may be over before its output is, when it left a process behind that holds it:
// that output is whole once the cluster ends it, however late. One that breaks off is not,
// and then its command did not succeed.
func TestSuccessNeedsWholeOutputs(t *testing.T) {
	const stdout, stderr, long = 1, 3, 300 << 10
	send := func(parts ...[]byte) func(net.Conn) {
		return func(c net.Conn) {
			time.Sleep(lateOutput)
			_, _ = c.Write(slices.Concat(parts...))
		}
	}
	reset := func(id byte) []byte { return frame(spdyControl|3, 8, 0, 0, 0, id, 0, 0, 0, 5) }
	fin := func(id uint32) []byte { return frame(id, flagFin) }
	more, exit := append(frame(stdout, 5), "later"...), &kubeproxy.ExitError{Code: 3}
	for name, c := range map[string]struct {
		end  error // the status
		then func(net.Conn)
		want error
		more int // bytes of output behind the status
	}{
		"ends later":                 {nil, send(more, fin(stderr), fin(stdout)), nil, 5},
		"is reset later":             {nil, send(more, reset(stderr), reset(stdout)), nil, 5},
		"breaks":                     {nil, send(more), kubeproxy.ErrTruncated, 5},
		"breaks, the other one ends": {nil, send(more, fin(stdout)), kubeproxy.ErrTruncated, 5},
		"breaks in its last frame":   {nil, send(fin(stderr), frame(stdout, flagFin|long), pattern(200<<10)), kubeproxy.ErrTruncated, 128 << 10},
		"breaks, another code":       {exit, send(more), exit, 5}, // no success, and what the cluster knows
	} {
		t.Run(name, func(t *testing.T) {
			noNewGoroutines(t)
			e := newEnv(t, kubetest.Options{Routes: map[string]http.HandlerFunc{kubetest.ExecPath: statusFirst(3, c.end, c.then)}})
			var out bytes.Buffer
			err := e.cluster(t).Exec(t.Context(), e.call(t, []string{"x"}, "stderr"), kubeproxy.Streams{Stdout: &out, Stderr: io.Discard})
			require.Equal(t, c.want, err)
			require.Equal(t, 32<<10+c.more, out.Len())
		})
	}
}

// What the client of a copy reads then and what the journal keeps: the hash is that of a
// whole one or none. The gateway has no limit of its own for an output that goes on behind
// the status; the idle one of the session ends it, and nobody knows then what was to come.
func TestCopyNeedsWholeOutput(t *testing.T) {
	for name, c := range map[string]struct {
		then func(net.Conn)
		told string // "": code 0
	}{
		"ends later": {func(c net.Conn) { time.Sleep(lateOutput); _, _ = c.Write(frame(1, flagFin)) }, ""},
		"breaks":     {func(net.Conn) {}, "the stream of the cluster broke"},
		"stays open": {func(c net.Conn) { _, _ = c.Read(make([]byte, 1)); time.Sleep(3 * time.Second) }, "session closed: idle timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			for protocol := range protocols {
				e := newExecEnvOf(t, (*execEnv).overTLS, statusFirst(2, nil, c.then))
				e.kids.idle = time.Second
				var out bytes.Buffer
				err := e.at.stream(t, protocol, execPath, command(copyOut...), remotecommand.StreamOptions{Stdout: &out})
				l := e.lines(t, 1)[0]
				require.Equal(t, 32<<10, out.Len(), protocol)
				require.EqualValues(t, out.Len(), l.RespBytes, protocol)
				if c.told == "" {
					require.NoError(t, err, protocol)
					require.NotEmpty(t, l.SHA256, protocol)
					continue
				}
				require.EqualError(t, err, "werbot: "+c.told, protocol)
				require.Contains(t, l.Error, c.told, protocol)
				require.Empty(t, l.SHA256, protocol)
			}
		})
	}
}
