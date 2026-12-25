package kubeproxy_test

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
)

// The fake API server is judged by the executor of client-go before the gateway is
// judged by the fake: both speak through the same code.
func TestReferenceExecutorAgainstKubetest(t *testing.T) {
	for protocol := range protocols {
		t.Run(protocol, func(t *testing.T) { runCommands(t, newShell(t).direct(), protocol) })
	}
}

func TestExecWebSocketV5(t *testing.T) { runCommands(t, newShell(t).relay(t), "WebSocket v5") }
func TestExecWebSocketV4(t *testing.T) { runCommands(t, newShell(t).relay(t), "WebSocket v4") }
func TestExecSPDY(t *testing.T)        { runCommands(t, newShell(t).relay(t), "SPDY") }

// runCommands runs each command of the shell at g.
func runCommands(t *testing.T, g target, protocol string) {
	t.Run("output", func(t *testing.T) {
		var out, errOut bytes.Buffer
		require.NoError(t, g.exec(t, protocol, remotecommand.StreamOptions{Stdout: &out, Stderr: &errOut}, "echo", "hi", "a b"))
		require.Equal(t, "hi a b\n", out.String())
		require.Equal(t, "warning\n", errOut.String())
	})
	t.Run("no stderr", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, g.exec(t, protocol, remotecommand.StreamOptions{Stdout: &out}, "echo", "hi"))
		require.Equal(t, "hi\n", out.String())
	})
	t.Run("exit code", func(t *testing.T) {
		err := g.exec(t, protocol, remotecommand.StreamOptions{Stdout: io.Discard}, "exit")
		var code utilexec.CodeExitError
		require.ErrorAs(t, err, &code)
		require.Equal(t, 3, code.ExitStatus())
	})
	t.Run("failure", func(t *testing.T) {
		require.EqualError(t, g.exec(t, protocol, remotecommand.StreamOptions{Stdout: io.Discard}, "none"), "no such command")
	})
	t.Run("a big output comes whole", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, g.exec(t, protocol, remotecommand.StreamOptions{Stdout: &out}, "big"))
		require.Equal(t, bigSize, out.Len())
	})
	t.Run("input", func(t *testing.T) {
		var out bytes.Buffer
		r, w := io.Pipe()
		defer w.Close()              //nolint:errcheck // the input stays open
		go io.WriteString(w, "ls\n") //nolint:errcheck // the output shows it
		require.NoError(t, g.exec(t, protocol, remotecommand.StreamOptions{Stdin: r, Stdout: &out}, "line"))
		require.Equal(t, "ls\n", out.String())
	})
	t.Run("input nobody reads", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, g.exec(t, protocol, remotecommand.StreamOptions{Stdin: endless{}, Stdout: &out}, "big"))
		require.Equal(t, bigSize, out.Len())
	})
	t.Run("the end of the input", func(t *testing.T) {
		if protocol == "WebSocket v4" {
			t.Skip("version 4 has no signal for it over a WebSocket")
		}
		var out bytes.Buffer
		in := strings.Repeat("0123456789abcdef", bigSize/16)
		require.NoError(t, g.exec(t, protocol, remotecommand.StreamOptions{Stdin: strings.NewReader(in), Stdout: &out}, "cat"))
		require.True(t, in == out.String(), "the input comes back whole")
	})
	t.Run("terminal", func(t *testing.T) {
		var out bytes.Buffer
		sizes := &sizeQueue{{Width: 80, Height: 24}, {Width: 120, Height: 40}}
		require.NoError(t, g.exec(t, protocol, remotecommand.StreamOptions{Stdout: &out, Tty: true, TerminalSizeQueue: sizes}, "size"))
		require.True(t, strings.HasSuffix(out.String(), "120x40\n"), out.String()) // the first may be replaced by the second
	})
}

// sizeQueue gives its sizes, then none.
type sizeQueue []remotecommand.TerminalSize

func (q *sizeQueue) Next() *remotecommand.TerminalSize {
	if len(*q) == 0 {
		return nil
	}
	s := (*q)[0]
	*q = (*q)[1:]
	return &s
}

// endless is an input without an end.
type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }
