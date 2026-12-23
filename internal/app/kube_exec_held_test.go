package app

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/recorder"
)

// holdFilter keeps the output of a command until its end, as a filter does with a word
// that may go on, and fails on it while fail is set.
type holdFilter struct{ hideFilter }

func (f holdFilter) Stream(dst io.Writer) io.WriteCloser { return &holdStream{f: f, dst: dst} }

type holdStream struct {
	f    holdFilter
	dst  io.Writer
	held bytes.Buffer
}

func (s *holdStream) Write(p []byte) (int, error) { return s.held.Write(p) }

func (s *holdStream) Close() error {
	if s.f.fail.Load() {
		return errors.New("cannot mask")
	}
	_, err := s.dst.Write(s.held.Bytes())
	return err
}

// What a filter holds until the command is over can be lost at its end only: the filter
// fails on it, or the recording does. The command ended well, but its output did not
// arrive, so its client, the journal and the session say why, whatever its code was.
func TestKubeExecHeldOutputLost(t *testing.T) {
	k := startKubeExec(t)
	k.addResource(t, "box", "ssh")
	var fail atomic.Bool
	data := t.TempDir()
	k.gwSSH = k.filterFrontIn(t, holdFilter{hideFilter{&fail}}, data)
	k.resourceReady(t, "box")
	cfg := k.front(t)
	noRecording := func(child uuid.UUID) { // a folder is where its first chunk goes
		require.NoError(t, os.MkdirAll(filepath.Join(data, "spool", child.String(), "00000000.chunk", "x"), 0o700))
	}

	var parent uuid.UUID
	var told []string
	for _, protocol := range []string{"WebSocket", "SPDY"} {
		for _, code := range []int{0, 3} {
			for _, c := range []struct {
				name, reason, text string
				lose               func(child uuid.UUID)
			}{
				{"nothing is lost", "closed", "", func(uuid.UUID) {}},
				{"filter", gateway.EndReasonFilterFailed, "werbot: PII filter failed", func(uuid.UUID) { fail.Store(true) }},
				{"recording", recorder.EndReasonRecordingUnavailable, "werbot: session closed: recording unavailable", noRecording},
			} {
				row, out, err := k.held(t, cfg, protocol, code, c.lose)
				fail.Store(false)
				parent, told = row.parent, append(told, c.text)
				name := []any{"%s, %s, code %d: %v", c.name, protocol, code, err}
				assert.Equal(t, c.reason, row.reason, name...)
				assert.Equal(t, code, row.exit, name...) // what the cluster said of the command
				if c.text == "" {
					assert.Equal(t, code, execCode(err), name...)
					assert.True(t, out == k.file, name...)
					continue
				}
				assert.EqualError(t, err, c.text, name...)
				assert.Empty(t, out, name...)
			}
		}
	}
	require.NoError(t, k.terminate(t, parent, "done"))
	var kept []string
	for _, l := range k.journal(t, parent) {
		kept = append(kept, l.Error)
	}
	assert.Equal(t, told, kept, "the journal tells what the client read")

	out, code := k.exec(t, k.gwSSH, "alice+box", "echo ok")
	assert.Equal(t, []any{"ok\n", 0}, []any{out, code}, "ssh")
	fail.Store(true)
	out, code = k.exec(t, k.gwSSH, "alice+box", "echo ok")
	assert.Equal(t, -1, code, "ssh tells no code: %s", out)
	assert.NotContains(t, out, "ok")
}

// held runs a command whose output comes after lose, with the child of the command.
func (k *execStack) held(t *testing.T, cfg *rest.Config, protocol string, code int, lose func(child uuid.UUID)) (childSession, string, error) {
	t.Helper()
	var out strings.Builder
	done := make(chan error, 1)
	go func() {
		done <- kubectlExec(t, cfg, protocol, remotecommand.StreamOptions{Stdout: &out}, "held", map[int]string{0: "0", 3: "3"}[code])
	}()
	lose(k.child(t, false).id)
	k.gate <- struct{}{}
	err := <-done
	return k.child(t, true), out.String(), err
}
