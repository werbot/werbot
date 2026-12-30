package kubeproxy_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// A command that is cut while its child ends has no code of its own for its client and
// the journal, and a copy no hash. After a clean end both are as they were, and an error
// that the command ended with stays the one that is told.
func TestExecCutAtEnd(t *testing.T) {
	for name, c := range map[string]struct {
		atEnd error
		told  string // "": as the command ended
	}{
		"clean":     {nil, ""},
		"no reason": {context.Canceled, ""}, // its client left after all of it
		"filter":    {reason(gateway.EndReasonFilterFailed), "werbot: PII filter failed"},
		"recording": {reason("recording_unavailable"), "werbot: session closed: recording unavailable"},
		"held":      {gateway.ErrStaleHeld, "werbot: session closed: " + gateway.HeldText},
	} {
		t.Run(name, func(t *testing.T) {
			for protocol := range protocols {
				e := newExecEnv(t, (*execEnv).overTLS, func(ctx context.Context, c *kubetest.Command) error {
					if c.Args[0] == "tar" {
						return write(c, 1<<10)
					}
					return shell(ctx, c)
				})
				e.kids.atEnd = c.atEnd
				run := func(args ...string) error {
					return e.at.stream(t, protocol, execPath, command(args...), remotecommand.StreamOptions{Stdout: io.Discard})
				}
				ends := []error{run("echo", "hi"), run("exit"), run(copyOut...)}
				lines := e.lines(t, len(ends))
				for i, code := range []int{0, 3, 0} {
					l := lines[i]
					require.Equal(t, c.told, l.Error, "%s, %s", protocol, l.Query)
					if c.told != "" {
						require.EqualError(t, ends[i], c.told, protocol)
						require.Empty(t, l.SHA256, protocol)
						continue
					}
					var exit utilexec.CodeExitError
					require.Equal(t, code != 0, errors.As(ends[i], &exit), "%s: %v", protocol, ends[i])
					require.Equal(t, code, exit.Code, protocol)
					require.Equal(t, i == 2, l.SHA256 != "", protocol)
				}

				e.up.fail(errors.New("down"))
				require.ErrorContains(t, run("echo", "hi"), "werbot: kubernetes API unavailable", protocol)
			}
		})
	}
}
