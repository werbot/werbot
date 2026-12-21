//go:build !windows

package werbot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/clientauth"
)

// clientEnv turns the test binary into the werbot client: "cli" runs its
// arguments, "exit" ends with code 3 while a refresh is running.
const clientEnv = "WERBOT_TEST_CLIENT"

func TestMain(m *testing.M) {
	switch os.Getenv(clientEnv) {
	case "cli":
		Main("werbot", cli.Run)
	case "exit":
		Main("werbot", exitDuringRefresh)
	default:
		os.Exit(m.Run())
	}
}

func exitDuringRefresh(ctx context.Context, _ []string, getenv func(string) string, _ io.Writer) error {
	p, err := clientauth.Current(getenv("WERBOT_HOME"), getenv)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if _, err := p.Token(ctx); !errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("the refresh ended early: %w", err)
	}
	return codeErr(3)
}

// refreshStand is a server whose token endpoint is slow or silent, and a
// profile home with an expired access token.
type refreshStand struct {
	werbotv1connect.UnimplementedResourceServiceHandler
	home   string
	asked  chan struct{} // one value per refresh request
	delay  atomic.Int64  // nanoseconds before the token answer
	bearer atomic.Value  // Authorization of the last API request
}

// silent is a delay longer than every test.
const silent = time.Hour

func newRefreshStand(t *testing.T, delay time.Duration) *refreshStand {
	t.Helper()
	s := &refreshStand{home: t.TempDir(), asked: make(chan struct{}, 16)}
	s.delay.Store(int64(delay))
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewResourceServiceHandler(s))
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != "refresh_token" { // the agent token exchange of werbot mcp
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.asked <- struct{}{}
		select {
		case <-time.After(time.Duration(s.delay.Load())):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"access-2","refresh_token":"refresh-2","expires_in":600}`)
		case <-r.Context().Done():
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p := &clientauth.Profile{Server: srv.URL, Login: "alice", UserID: uuid.New(), OrgID: uuid.New(),
		AccessToken: "access-1", RefreshToken: "refresh-1", AccessExpiry: time.Now().Add(-time.Minute)}
	require.NoError(t, p.Save(s.home))
	return s
}

func (s *refreshStand) ListAccessibleResources(_ context.Context, r *connect.Request[werbotv1.ListAccessibleResourcesRequest]) (*connect.Response[werbotv1.ListAccessibleResourcesResponse], error) {
	s.bearer.Store(r.Header().Get("Authorization"))
	return connect.NewResponse(&werbotv1.ListAccessibleResourcesResponse{}), nil
}

// client is the werbot client process of the stand. Its stdin stays open.
func (s *refreshStand) client(t *testing.T, mode string, args ...string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...) //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), clientEnv+"="+mode, "WERBOT_HOME="+s.home, "WERBOT_SERVER=")
	out := &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = out, out
	return cmd, out
}

// interrupt starts the client, sends it SIGINT once it refreshes and again
// 250 ms later, and returns how long the client took to end.
func (s *refreshStand) interrupt(t *testing.T, stdin string, args ...string) time.Duration {
	t.Helper()
	cmd, out := s.client(t, "cli", args...)
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	_, err = io.WriteString(in, stdin)
	require.NoError(t, err)
	select {
	case <-s.asked:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("no refresh: %s", out)
	}
	started := time.Now()
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	defer time.AfterFunc(250*time.Millisecond, func() { _ = cmd.Process.Signal(os.Interrupt) }).Stop()
	_ = cmd.Wait()
	return time.Since(started)
}

func (s *refreshStand) profile(t *testing.T) *clientauth.Profile {
	t.Helper()
	p, err := clientauth.Current(s.home, func(string) string { return "" })
	require.NoError(t, err)
	return p
}

// requireUnlocked checks that no lock is left and that the next command works
// at once with the token wanted.
func (s *refreshStand) requireUnlocked(t *testing.T) {
	t.Helper()
	locks, err := filepath.Glob(filepath.Join(s.home, "*", ".lock"))
	require.NoError(t, err)
	require.Empty(t, locks)
	s.delay.Store(0)
	cmd, out := s.client(t, "cli", "ls")
	started := time.Now()
	require.NoError(t, cmd.Run(), out)
	assert.Less(t, time.Since(started), refreshGrace)
	assert.Contains(t, out.String(), "No accessible resources")
	assert.Equal(t, "Bearer access-2", s.bearer.Load())
}

// A client interrupted while the server does not answer its refresh ends
// within the grace time and leaves the profile unlocked. werbot mcp is not
// here: it finishes the calls it has before it ends.
func TestInterruptedRefreshLeavesNoLock(t *testing.T) {
	for _, args := range [][]string{
		{"ls"},
		{"proxy", "db"},
		{"connect", "db"},
		{"agent", "run", "--agent", "bot", "--", "true"},
	} {
		t.Run(args[0], func(t *testing.T) {
			t.Parallel()
			s := newRefreshStand(t, silent)
			assert.Less(t, s.interrupt(t, "", args...), refreshGrace+time.Second)
			assert.Equal(t, "refresh-1", s.profile(t).RefreshToken)
			s.requireUnlocked(t)
		})
	}
}

// A refresh that the server answers within the grace time is saved: the next
// command does not send the spent refresh token again.
func TestInterruptedRefreshIsSaved(t *testing.T) {
	const call = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_resources","arguments":{}}}` + "\n"
	for command, stdin := range map[string]string{"ls": "", "mcp": call} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			s := newRefreshStand(t, 500*time.Millisecond)
			assert.Less(t, s.interrupt(t, stdin, command), refreshGrace)
			p := s.profile(t)
			assert.Equal(t, "access-2", p.AccessToken)
			assert.Equal(t, "refresh-2", p.RefreshToken)
			s.requireUnlocked(t)
			assert.Empty(t, s.asked)
		})
	}
}

// A command that ends with its own exit code during a refresh keeps the code
// and leaves the profile unlocked.
func TestExitCodeDuringRefresh(t *testing.T) {
	s := newRefreshStand(t, silent)
	cmd, out := s.client(t, "exit")
	var ee *exec.ExitError
	require.ErrorAs(t, cmd.Run(), &ee)
	assert.Equal(t, 3, ee.ExitCode(), out)
	s.requireUnlocked(t)
}
