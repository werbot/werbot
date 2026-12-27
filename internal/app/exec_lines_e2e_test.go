//go:build unix

package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver"
)

// twoCommands are texts in which a shell reads two commands: the second one
// creates the file "second" in the home directory. Every rule must answer for
// both of them.
var twoCommands = map[string]string{
	"backslash before CR LF":           "echo a \\\r\ntouch second",
	"CR before a hash":                 "echo a\r# ; touch second",
	"CR before a hash in sh -c":        "sh -c 'echo a\r# ; touch second'",
	"comment that ends in a backslash": "echo a # c \\\ntouch second",
	"here-document with a joined line": "cat <<E\n\\\nE\ntouch second\nE",
	"here-document in backquotes":      "echo `cat <<E\n\\\\`\ntouch second\nE\n`",
	"here-document after an expansion": "cat <<E\n${x}E\n: '\nE\ntouch second\n: '",
	"here-document before a group":     "cat <<E; (\n: '\nE\ntouch second #'\n)\nE",
	"backquotes in backquotes":         "echo `echo \\`echo \\\\\\`touch second\\\\\\`\\``",
}

// created tells whether the file "second" exists in dir, and removes it.
func created(t *testing.T, dir string) bool {
	t.Helper()
	err := os.Remove(filepath.Join(dir, "second"))
	if err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	return err == nil
}

func TestE2EExecTwoCommandsUnderDeny(t *testing.T) {
	s, srv, home := shellStack(t)
	s.commandRule(t, srv, "deny", "Not here", "opaque", "destructive")
	const refused = "Command denied: Not here\r\n"
	require.Eventually(t, func() bool {
		_, stderr, code := s.execSplit(t, "./unknown")
		return stderr == refused && code == 1
	}, settle, 100*time.Millisecond)

	_, stderr, code := s.execSplit(t, "echo a; touch second")
	require.Zero(t, code, stderr)
	require.True(t, created(t, home), "a command without the classes of the rule runs on the target")

	for name, cmd := range twoCommands {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := s.execSplit(t, cmd)
			assert.Equal(t, refused, stderr)
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.False(t, created(t, home), "the second command ran")
		})
	}
}

func TestE2EExecTwoCommandsUnderOnly(t *testing.T) {
	s, srv, home := shellStack(t)
	s.onlyApp(t, srv)

	_, stderr, code := s.execSplit(t, "echo a; touch app/second")
	require.Zero(t, code, stderr)
	require.True(t, created(t, filepath.Join(home, "app")), "a command inside the folder runs on the target")
	_, stderr, code = s.execSplit(t, "cat > app/second <<EOF\nExecStart=/bin/app \\\n  --name $USER # EOF\nEOF\n")
	require.Zero(t, code, stderr)
	require.True(t, created(t, filepath.Join(home, "app")), "a file inside the folder is written with a here-document")

	for name, cmd := range twoCommands {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := s.execSplit(t, cmd)
			assert.Equal(t, outsideDenied, stderr)
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.False(t, created(t, home), "the second command ran")
		})
	}
}

func TestE2EExecTwoCommandsUnderApproval(t *testing.T) {
	s, srv, home := shellStack(t)
	carol := s.addAdmin(t, "carol")
	requestPolicy(t, signIn(t, s.url, "alice@example.com"), "srv-commands", false, srv)
	s.commandRule(t, srv, "approval", "", "opaque")
	s.denyDestructive(t, srv) // the rule before it has reached the gateway too

	_, stderr, code := s.execSplit(t, "echo a; touch second")
	require.Zero(t, code, stderr)
	require.True(t, created(t, home), "a command without the class of the rule runs unasked")

	for name, cmd := range twoCommands {
		t.Run(name, func(t *testing.T) {
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.execSplit(t, cmd)
			}()
			id := s.pendingCommand(t)
			assert.False(t, created(t, home), "the second command ran before the approval")

			_, err := carol.req.Approve(context.Background(), connect.NewRequest(&werbotv1.ApproveRequest{Id: id}))
			require.NoError(t, err)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the approved command did not end within 10s of the decision")
			}
			assert.True(t, created(t, home), "both commands run once approved")
		})
	}
}

// A command keeps the classes of its text whatever ends its lines.
func TestE2EExecDestructiveWithCRLFDenied(t *testing.T) {
	s, srv, home := shellStack(t)
	s.denyDestructive(t, srv)

	_, stderr, code := s.execSplit(t, "rm -rf app\r\n")
	assert.Equal(t, "Command denied: "+denyMessage+"\r\n", stderr)
	assert.Equal(t, 1, code)
	assert.DirExists(t, filepath.Join(home, "app"))
}

// No rule names agents here: their baseline refuses what nobody can read.
func TestE2EAgentExecTwoCommandsDenied(t *testing.T) {
	s, _, p := agentStack(t)
	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})
	for name, cmd := range twoCommands {
		require.Equal(t, "ok", m.exec(t, "echo a").Status, "a read command of the agent runs")
		assert.Equal(t, "denied", m.exec(t, cmd).Status, name)
	}
}
