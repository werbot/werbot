package app

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// kubectl is one kubectl with a kubeconfig; websocket sets both of its protocol
// switches, which are explicit so that a default cannot hide a protocol.
type kubectl struct {
	kubectlBin
	config, home string
	websocket    bool
}

func (k kubectl) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, k.path, append([]string{"--kubeconfig", k.config, "-n", kindNamespace}, args...)...) //nolint:gosec // a kubectl of the stand
	on := strconv.FormatBool(k.websocket)
	cmd.Env = []string{"HOME=" + k.home, "PATH=" + os.Getenv("PATH"), "TERM=xterm",
		"KUBECTL_REMOTE_COMMAND_WEBSOCKETS=" + on, "KUBECTL_PORT_FORWARD_WEBSOCKETS=" + on}
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

// outcome is what a kubectl printed and its exit code.
type outcome struct {
	out, errOut string
	code        int
}

func exitOf(t *testing.T, err error) int {
	t.Helper()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	require.NoError(t, err)
	return -1
}

func (k kubectl) run(t *testing.T, stdin io.Reader, args ...string) outcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := k.command(ctx, args...)
	var out, errOut strings.Builder
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &out, &errOut
	code := exitOf(t, cmd.Run())
	return outcome{out: out.String(), errOut: errOut.String(), code: code}
}

// ok is run of a command that has to succeed.
func (k kubectl) ok(t *testing.T, args ...string) string {
	t.Helper()
	r := k.run(t, nil, args...)
	require.Zero(t, r.code, "%s: %s", args, r.errOut)
	return r.out
}

// kubeProc is a kubectl that goes on until the test or the gateway ends it.
type kubeProc struct {
	args        []string
	out, errOut syncBuffer
	done        chan struct{}
	code        int // once done
}

func (k kubectl) start(t *testing.T, args ...string) *kubeProc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := k.command(ctx, args...)
	p := &kubeProc{args: args, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = &p.out, &p.errOut
	require.NoError(t, cmd.Start())
	go func() {
		var exit *exec.ExitError
		if err := cmd.Wait(); errors.As(err, &exit) {
			p.code = exit.ExitCode()
		}
		close(p.done)
	}()
	t.Cleanup(func() {
		cancel()
		<-p.done
	})
	return p
}

// says waits until the output of p has text.
func (p *kubeProc) says(t *testing.T, text string) {
	t.Helper()
	require.Eventually(t, func() bool { return strings.Contains(p.out.String(), text) }, 30*time.Second, 20*time.Millisecond,
		"want %q, stderr %q", text, &p.errOut)
}

// ends waits at most for within and returns the exit code of p, or fails the
// test and returns 0.
func (p *kubeProc) ends(t *testing.T, within time.Duration) int {
	t.Helper()
	select {
	case <-p.done:
		return p.code
	case <-time.After(within):
		t.Errorf("kubectl %s goes on after %s, stderr %q", p.args, within, p.errOut.String())
		return 0
	}
}
