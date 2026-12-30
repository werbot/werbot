package werbottest

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/app"
	"github.com/werbot/werbot/sdk"
)

// startTries bounds the starts of one server: another process can take a
// port of serverEnv between freeAddr and the server's bind.
const startTries = 3

// newEnv is serverEnv; a test replaces it to hand the server a taken port.
var newEnv = serverEnv

// run is one werbot-server in the test process.
type run struct {
	vars    map[string]string
	cancel  context.CancelFunc
	stopped chan struct{}
	err     error // valid once stopped is closed
}

// launch starts werbot-server with args and vars, its log going to log, with
// the source of plans plans (nil: none).
func launch(args []string, vars map[string]string, log io.Writer, plans sdk.OrgPlans) *run {
	ctx, cancel := context.WithCancel(context.Background())
	r := &run{vars: vars, cancel: cancel, stopped: make(chan struct{})}
	go func() {
		defer close(r.stopped)
		r.err = app.RunWithOptions(ctx, args, func(k string) string { return vars[k] }, log,
			app.Options{LicenseKeys: map[string]ed25519.PublicKey{"test": issuerPub}, OrgPlans: plans})
	}()
	return r
}

// stop stops the server within 10s and reports its error.
func (r *run) stop(t testing.TB) {
	r.cancel()
	select {
	case <-r.stopped:
		if r.err != nil {
			t.Errorf("werbottest: server: %v", r.err)
		}
	case <-time.After(10 * time.Second):
		t.Error("werbottest: server did not stop within 10s")
	}
}

// ready reports whether this server answers 200 on /readyz. Its row in
// server_instance of its own database says it has bound all its listeners.
// Before that another process may hold the HTTP port and answer for it.
func (r *run) ready(system *pgxpool.Pool) bool {
	var bound bool
	err := system.QueryRow(context.Background(), "SELECT EXISTS (SELECT 1 FROM server_instance WHERE internal_url = $1)",
		r.vars["WERBOT_INTERNAL_URL"]).Scan(&bound)
	if err != nil || !bound {
		return false
	}
	res, err := http.Get("http://" + r.vars["WERBOT_HTTP_ADDR"] + "/readyz")
	if err != nil {
		return false
	}
	_ = res.Body.Close()
	return res.StatusCode == http.StatusOK
}

// startServer starts werbot-server on the database at dbURL, which system
// reads as werbot_system, and waits until it is ready; a server that stops
// first because a port was taken starts again on fresh ports (same secret
// key and data directory), at most startTries times. Its log goes to log and
// its plans come from plans (nil: none). The test cleanup stops it.
func startServer(t testing.TB, dbURL string, system *pgxpool.Pool, args []string, log io.Writer, plans sdk.OrgPlans, setEnv func(map[string]string)) *run {
	t.Helper()
	var first map[string]string
	for try := 1; ; try++ {
		vars := newEnv(t, dbURL)
		if first == nil {
			first = vars
		}
		// the first start may have sealed its CA on the database already
		vars["WERBOT_SECRET_KEY"], vars["WERBOT_DATA_DIR"] = first["WERBOT_SECRET_KEY"], first["WERBOT_DATA_DIR"]
		setEnv(vars)
		r := launch(args, vars, log, plans)
		t.Cleanup(func() { r.stop(t) })
		waitUntil(t, r.stopped, 30*time.Second, "server ready", func() bool { return r.ready(system) })
		select {
		case <-r.stopped:
		default:
			return r
		}
		if try == startTries || !errors.Is(r.err, syscall.EADDRINUSE) {
			t.Fatalf("werbottest: server stopped before server ready: %v", r.err)
		}
		r.err = nil // retried: its cleanup reports nothing
	}
}

// waitUntil polls cond until it holds or the server stopped; it fails the
// test after d.
func waitUntil(t testing.TB, stopped <-chan struct{}, d time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		select {
		case <-stopped:
			return
		default:
		}
		if cond() {
			return
		}
	}
	t.Fatalf("werbottest: no %s within %s", what, d)
}
