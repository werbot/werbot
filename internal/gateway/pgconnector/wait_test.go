package pgconnector

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// holdTurns takes every place of the parser for long texts; the returned
// function gives them back.
func holdTurns(t *testing.T) (release func()) {
	t.Helper()
	free := make(chan struct{})
	release = sync.OnceFunc(func() { close(free) })
	t.Cleanup(release)
	for range max(1, runtime.GOMAXPROCS(0)/2) {
		held := make(chan struct{})
		go sqlclass.Turns.Run(t.Context(), "another person", func() { close(held); <-free })
		<-held
	}
	return release
}

// A rule that comes while a statement waits for its class keeps it from the
// database, though the session ran one of the same class before.
func TestRuleOfTheWaitKeepsTheStatement(t *testing.T) {
	warm(t)
	cfg, secret, owner := tableDB(t)
	for name, tc := range map[string]struct {
		decision gateway.Decision
		message  string
	}{
		"deny":     {gateway.Decision{Reasons: []string{"command:d"}}, "not allowed (write)"},
		"approval": {gateway.Decision{Obligations: []string{gateway.ObligationApproval}}, "approval denied"},
	} {
		t.Run(name, func(t *testing.T) {
			h, rec := newHooks(nil)
			rec.approveErr = gateway.ErrApprovalDenied
			rec.pdp.rule = func(gateway.AccessRequest) gateway.Decision { return allow }
			p := serveProxy(t.Context(), t, testResource(t, cfg), secret, withHooks(h))
			conn := clientOf(t, p, cfg.GetDatabase(), nil, nil)
			_, err := conn.Exec(t.Context(), "UPDATE t SET a = 2 WHERE id = 1").ReadAll()
			require.NoError(t, err)

			release := holdTurns(t)
			done := make(chan error, 1)
			go func() {
				// No class cache knows it from an earlier test.
				_, err := conn.Exec(t.Context(), fmt.Sprintf("UPDATE t SET a = 3 WHERE id = 1 -- %d %s", time.Now().UnixNano(), strings.Repeat("v", 5000))).ReadAll()
				done <- err
			}()
			time.Sleep(300 * time.Millisecond) // it waits for a place
			require.Empty(t, done)
			rec.pdp.set(func(gateway.AccessRequest) gateway.Decision { return tc.decision })
			release()

			err = <-done
			require.Equal(t, "2", value(t, owner, "select a from t"))
			require.Equal(t, "werbot: query denied: "+tc.message, pgErr(t, err).Message)
		})
	}
}
