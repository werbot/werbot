package gateway

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

// leaks reports whether text holds the resolved value or the login material.
func leaks(text string) bool {
	return strings.Contains(text, valueMarker) || strings.Contains(text, jwtMarker) || strings.Contains(text, secretIDMarker)
}

// debugDefault sends the default logger to e's log at debug level for the test.
func debugDefault(t *testing.T, e *pipeEnv) {
	t.Helper()
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(e.log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
}

// The resolved value and the login material (workload JWT, stored
// secret_id or token) never reach the log (debug included), the errors of
// Open and Run, or a spool file: on success, on a connector failure and on a
// store failure.
func TestSecretValueNeverLogged(t *testing.T) {
	for _, method := range []string{"jwt", "approle", "token"} {
		t.Run(method, func(t *testing.T) { secretNeverLogged(t, method) })
	}
}

func secretNeverLogged(t *testing.T, method string) {
	t.Helper()
	e, store, dir := newRefEnv(t)
	if method != "jwt" { // login material from GetSecretStoreAuth
		st, f := testStore(t, valueMarker)
		st.AuthMethod = method
		e.p.resolver.Update([]*gatewayv1.SecretStore{st})
		store = f
	}
	debugDefault(t, e)
	s := e.open(t, "fake", KindExec)
	err := e.p.Run(t.Context(), s, funcConn{typ: "fake", kinds: []Kind{KindExec}, serve: func(context.Context, *Session) error {
		return errors.New("target refused the login")
	}})
	requireCleanError(t, err, "Run")
	store.set(func(f *storeFake) { f.err = sdksecrets.ErrUnavailable })
	_, err = e.p.Open(t.Context(), e.req("fake", KindExec))
	requireCleanError(t, err, "Open")
	probe, _, err := e.p.health.readonly.cred(t.Context(), s.Resource.ID, 1, slotAgentReadonly)
	require.NoError(t, err)
	_, _, err = e.p.health.readonly.resolve(t.Context(), []Secret{probe})
	requireCleanError(t, err, "probe")
	e.f.with(func(f *fakeControl) { f.upErr = errDown }) // keep later ends on disk
	store.set(func(f *storeFake) { f.err = nil })
	s = e.open(t, "fake", KindExec)
	e.p.abort(s)

	require.Contains(t, e.log.String(), "session: connector failed", "the log was written")
	if leaks(e.log.String()) {
		t.Fatal("the log holds secret material")
	}
	require.Positive(t, spoolFilesClean(t, dir), "the end of the last session is on disk")
}

// requireCleanError fails when err is nil or holds secret material.
func requireCleanError(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil || leaks(err.Error()) {
		t.Fatal("the " + what + " error is missing or holds secret material")
	}
}

// spoolFilesClean fails when a file under dir holds secret material; it
// returns the number of files read.
func spoolFilesClean(t *testing.T, dir string) (files int) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // a file of the test's spool
		if err != nil {
			return err
		}
		files++
		if leaks(string(b)) {
			t.Fatal("a spool file holds secret material")
		}
		return nil
	}))
	return files
}

// A connector error that echoes the resolved value is logged redacted.
func TestResolvedSecretRedacted(t *testing.T) {
	e, _, _ := newRefEnv(t)
	s := e.open(t, "fake", KindExec)
	_ = e.p.Run(t.Context(), s, funcConn{typ: "fake", kinds: []Kind{KindExec}, serve: func(_ context.Context, s *Session) error {
		return errors.New("auth failed for password " + string(s.Secret.Value))
	}})
	require.Contains(t, e.log.String(), "auth failed for password [redacted]")
	if strings.Contains(e.log.String(), valueMarker) {
		t.Fatal("the log holds the resolved value")
	}
}
