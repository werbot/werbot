//go:build install

package install

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

const loginWait = 30 * time.Second // device flow: one poll interval of 5 s after the approval

var (
	userCode = regexp.MustCompile(`enter code (\S+)`)

	// werbot is the client of this tree, built once for the tests that sign in
	werbotOnce sync.Once
	werbotBin  string
	werbotErr  error
	binDir     string
)

// werbot returns the path of the client built from this tree for the host.
func werbot(t testing.TB) string {
	t.Helper()
	werbotOnce.Do(func() {
		if binDir, werbotErr = os.MkdirTemp("", "werbot-install-bin-"); werbotErr != nil {
			return
		}
		werbotBin = binDir + "/werbot"
		cmd := exec.Command("go", "build", "-o", werbotBin, "./cmd/werbot") //nolint:gosec // fixed binary, a path of its own
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			werbotErr = errors.New("go build ./cmd/werbot: " + err.Error() + "\n" + string(out))
		}
	})
	require.NoError(t, werbotErr)
	return werbotBin
}

// lockedBuffer is the output of a process that the test reads while it runs.
type lockedBuffer struct {
	mu sync.Mutex
	sb strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.String()
}

// login signs alice in to the stand with werbot login --device into a new WERBOT_HOME, approves the code
// as alice and returns that home.
func (s *stand) login(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	cmd := exec.Command(werbot(t), "login", "--device", "--server", s.url()) //nolint:gosec // host build of werbot
	cmd.Env = append(os.Environ(), "WERBOT_HOME="+home)
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	within(t, loginWait, "werbot login prints a device code", func() error {
		if !userCode.MatchString(out.String()) {
			return errors.New("no code yet")
		}
		return nil
	})
	_, err := s.api.OAuth.ApproveDeviceCode(context.Background(), connect.NewRequest(&werbotv1.ApproveDeviceCodeRequest{
		UserCode: userCode.FindStringSubmatch(out.String())[1],
	}))
	require.NoError(t, err)
	select {
	case err := <-done:
		require.NoError(t, err, "werbot login:\n%s", out.String())
	case <-time.After(loginWait):
		_ = cmd.Process.Kill()
		t.Fatalf("werbot login did not finish within %s:\n%s", loginWait, out.String())
	}
	return home
}

// werbotSSH runs werbot ssh resource -- command with the profile in home and returns its output.
func (s *stand) werbotSSH(home, resource string, command ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, werbotBin, append([]string{"ssh", resource, "--"}, command...)...) //nolint:gosec // host build of werbot
	cmd.Env = append(os.Environ(), "WERBOT_HOME="+home)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
