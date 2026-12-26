package sshconnector

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// TestSFTPServeRoundTrip: a file goes up and comes back byte for byte; the
// recording gets only kind file lines (with the transfer's sha256), never
// the stream; a clean end after the client closes exits 0.
func TestSFTPServeRoundTrip(t *testing.T) {
	e := newSFTPEnv(t, "")
	e.start(e.hooks())
	data := make([]byte, 1<<20)
	_, _ = rand.Read(data)
	require.NoError(t, e.c.Put("f", data, 32<<10))
	got, err := e.c.Get("f", 32<<10)
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, got), "the file came back changed")
	require.NoError(t, e.end())
	require.Equal(t, int32(0), e.exit.Load())

	sum := sha256.Sum256(data)
	var opens []string
	for _, en := range e.rec.mem.Entries() {
		require.Equal(t, "file", en.Kind)
		if en.Text == "open "+filepath.Join(e.home, "f") {
			opens = append(opens, strings.Join(en.Classes, ",")+" "+en.SHA256)
		}
	}
	want := hex.EncodeToString(sum[:])
	require.Equal(t, []string{"write " + want, "read " + want}, opens)
	in, out, _ := e.rec.get()
	require.Empty(t, in, "Recording.Input got the stream")
	require.Empty(t, out, "Recording.Output got the stream")
}

// TestSFTPNotMasked: a file holding the session secret passes unmasked,
// even with a Mask hook set.
func TestSFTPNotMasked(t *testing.T) {
	e := newSFTPEnv(t, "")
	h := e.hooks()
	secret := e.s.Secret.Value
	h.Mask = func(p []byte) []byte { return bytes.ReplaceAll(p, secret, []byte("*****")) }
	data := append([]byte("before "), append(secret, " after"...)...)
	require.NoError(t, os.WriteFile(filepath.Join(e.home, "s"), data, 0o600))
	e.start(h)
	got, err := e.c.Get("s", 1024)
	require.NoError(t, err)
	if !bytes.Equal(data, got) {
		t.Fatal("the file came back masked")
	}
	require.NoError(t, e.end())
}

// TestSFTPServeTargetWithoutSubsystem: a target without the sftp subsystem
// is refused with a fixed text that never holds the credential.
func TestSFTPServeTargetWithoutSubsystem(t *testing.T) {
	e := newSFTPEnv(t, "")
	tg := sshtest.StartTarget(t, "pw-"+rand.Text(), nil)
	e.s = newSession(t, tg, gateway.KindExec)
	e.s.Exec = &gateway.Exec{Command: connector.SFTPCommand, Stdin: strings.NewReader(""), Stdout: &lockedBuffer{},
		Stderr: e.notice, SetExitStatus: func(int) {}}
	err := wait(t, serve(gateway.WithHooks(t.Context(), e.hooks()), e.s))
	requireClientText(t, err, "sftp subsystem is not available on the target")
	if strings.Contains(err.Error(), tg.Password) {
		t.Fatal("the credential reached the Serve error")
	}
}

// TestSFTPServeNoHooks: without a PDP, a Snapshot hook or a snapshot the
// session is refused before the target is reached: no subsystem opens.
func TestSFTPServeNoHooks(t *testing.T) {
	e := newSFTPEnv(t, "")
	noPDP, noSnapshotHook, noSnapshot := e.hooks(), e.hooks(), e.hooks()
	noPDP.PDP, noSnapshotHook.Snapshot = nil, nil
	noSnapshot.PDP = e.pinned(nil) // a nil policy: no snapshot
	for name, h := range map[string]gateway.SessionHooks{"no PDP": noPDP, "no Snapshot hook": noSnapshotHook, "no snapshot": noSnapshot} {
		t.Run(name, func(t *testing.T) {
			dialed := false
			e.s.PinKey = func(string, []byte) error { dialed = true; return nil }
			e.s.Exec = &gateway.Exec{Command: connector.SFTPCommand, Stdin: strings.NewReader(""), Stdout: &lockedBuffer{},
				Stderr: e.notice, SetExitStatus: func(int) {}}
			err := wait(t, serve(gateway.WithHooks(t.Context(), h), e.s))
			requireClientText(t, err, "sftp: no policy for the session")
			require.False(t, dialed, "the target was reached")
		})
	}
}

// TestSFTPConnectorLifecycle: a cancel in the middle of a download ends
// Serve within a second without leaking goroutines or the credential.
func TestSFTPConnectorLifecycle(t *testing.T) {
	logs := captureLog(t)
	e := newSFTPEnv(t, "")
	require.NoError(t, os.WriteFile(filepath.Join(e.home, "big"), make([]byte, 1<<20), 0o600))
	base := runtime.NumGoroutine()
	e.start(e.hooks())
	h, err := e.c.Open("big", sftptest.FlagRead)
	require.NoError(t, err)
	_, err = e.c.ReadAt(h, 0, 32<<10)
	require.NoError(t, err)
	t0 := time.Now()
	e.cancel()
	require.NoError(t, wait(t, e.served), "a cancel is not an error")
	require.Less(t, time.Since(t0), time.Second)
	_ = e.user.Close()
	for deadline := time.Now().Add(2 * time.Second); runtime.NumGoroutine() > base && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	require.LessOrEqual(t, runtime.NumGoroutine(), base, "goroutines are left after the session")
	if strings.Contains(logs.String(), string(e.s.Secret.Value)) {
		t.Fatal("the credential reached slog")
	}
}

// TestSFTPServeApprovalWait: an op an approval is required for waits for
// it with the notice on stderr and reaches the target only once approved;
// a denial, a timeout or an unreachable server refuses it with the stage 18
// texts.
func TestSFTPServeApprovalWait(t *testing.T) {
	e := newSFTPEnv(t, approveDestructive)
	waiting, answer := make(chan string), make(chan error)
	e.approve = func(ctx context.Context, in gateway.ApprovalInput, notify func(id, url string, timeout time.Duration) error) error {
		if err := notify("a1", "https://werbot.test/approvals/a1", 5*time.Minute); err != nil {
			return err
		}
		waiting <- in.Command
		select {
		case err := <-answer:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	e.start(e.hooks())
	f := filepath.Join(e.home, "f")
	removeAnswered := func(answerErr error) error {
		require.NoError(t, os.WriteFile(f, []byte("x"), 0o600))
		got := make(chan error, 1)
		go func() { got <- e.c.Remove("f") }()
		select {
		case text := <-waiting:
			require.Equal(t, "remove "+f, text)
		case err := <-got:
			t.Fatalf("the remove ended (%v) without an approval wait", err)
		}
		_, err := os.Stat(f)
		require.NoError(t, err, "the target got the remove before the approval")
		answer <- answerErr
		return <-got
	}

	require.NoError(t, removeAnswered(nil))
	require.Equal(t, "Waiting for approval a1, timeout 5m\r\nhttps://werbot.test/approvals/a1\r\nApproved\r\n", e.notice.String())
	_, err := os.Stat(f)
	require.ErrorIs(t, err, os.ErrNotExist, "the approved remove did not run")
	for answerErr, msg := range map[error]string{
		gateway.ErrApprovalDenied:  "approval denied",
		gateway.ErrApprovalTimeout: "approval timed out",
		gateway.ErrNotReady:        dbproxy.ApprovalUnavailable,

		gateway.ErrTooManyApprovals: "too many approval requests, try again in a minute",
	} {
		requireDenied(t, removeAnswered(answerErr), msg)
		_, err := os.Stat(f)
		require.NoError(t, err, "a refused remove reached the target")
	}
	require.NoError(t, e.end())
	require.Equal(t, 1, strings.Count(e.notice.String(), "Approved\r\n"), "a refused approval said Approved")
	lines := recLines(e.rec)
	require.True(t, hasLine(lines, "remove "+f+" [destructive] approval [binding:b]"), "%q", lines)
	for _, msg := range []string{"approval denied", "approval timed out", dbproxy.ApprovalUnavailable} {
		require.Contains(t, lines, "remove "+f+" [destructive] deny [command:c1] err="+msg)
	}
}

// TestSFTPApprovalPathRulesChanged: a deny or an only path rule that comes
// during the approval wait refuses the approved op (Ruling G9).
func TestSFTPApprovalPathRulesChanged(t *testing.T) {
	deny, denyText := pathRule("deny", "no f", "~/f")
	only, onlyText := pathRule("only", "uploads only", "~/upload/**")
	for name, rule := range map[string]struct {
		r    *gatewayv1.PathRule
		text string
	}{"deny": {deny, denyText}, "only": {only, onlyText}} {
		t.Run(name, func(t *testing.T) {
			e := newSFTPEnv(t, approveDestructive)
			e.approve = func(context.Context, gateway.ApprovalInput, func(id, url string, timeout time.Duration) error) error {
				e.setPolicy(approveDestructive+rule.text, rule.r) // committed while the approver decides
				return nil
			}
			f := filepath.Join(e.home, "f")
			require.NoError(t, os.WriteFile(f, []byte("x"), 0o600))
			e.start(e.hooks())
			requireDenied(t, e.c.Remove("f"), "path rules changed during the approval; retry")
			_, err := os.Stat(f)
			require.NoError(t, err, "the target got the remove")
			require.NoError(t, e.end())
			require.True(t, hasLine(recLines(e.rec), "remove "+f+" [destructive] deny"), "%q", recLines(e.rec))
			require.Empty(t, e.notice.String(), "an approval without a wait wrote a notice")
		})
	}
}

// captureLog sends slog to a buffer for the test.
func captureLog(t *testing.T) *lockedBuffer {
	logs := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return logs
}
