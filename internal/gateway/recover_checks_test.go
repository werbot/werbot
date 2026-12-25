package gateway

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A check of a target that panics is an error of that resource; its slot is free again and the
// other resources are checked.
func TestPanicOfCheck(t *testing.T) {
	logs := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	synctest.Test(t, func(t *testing.T) {
		useRO(t, func(context.Context) (string, string) { panic(clientText) })
		useRC(t, func(_ context.Context, r Resource) ResourceCheck {
			if r.ID == uid(2) {
				panic(clientText)
			}
			return ResourceCheck{OK: true}
		})
		probed := rcres(1, 1)
		e := newRCEnv(probed, rcres(2, 1), rcres(3, 1), rores(4, "pending", 1), rcres(5, 1))
		e.h.checks.panics = e.h.panics
		cred, dial := e.h.checks.cred, e.h.dial
		e.h.checks.cred = func(ctx context.Context, id uuid.UUID, version int64, slot string) (Secret, int64, error) {
			if id == uid(5) {
				panic(clientText)
			}
			return cred(ctx, id, version, slot)
		}
		e.h.dial = func(ctx context.Context, addr string) error {
			if strings.HasPrefix(addr, "10.0.2.1:") {
				panic(clientText)
			}
			return dial(ctx, addr)
		}
		e.pass(t.Context())
		got := map[string]string{}
		for _, r := range e.h.take() {
			status, detail := r.GetAgentReadonlyStatus(), r.GetAgentReadonlyDetail()
			got[r.GetResourceId()] = strings.TrimSpace(strings.Join([]string{strconv.FormatBool(r.GetOk()), r.GetError(), status, detail}, " "))
		}
		require.Equal(t, map[string]string{
			uid(1).String(): "false internal error",
			uid(2).String(): "false internal error",
			uid(3).String(): "true",
			uid(4).String(): "true  error internal error",
			uid(5).String(): "false internal error",
		}, got)
		require.Contains(t, scrape(t, e.reg), panicsTotal+"4\n")
		require.Zero(t, len(e.h.readonly.sem)+len(e.h.readonly.running)+len(e.h.checks.sem)+len(e.h.checks.running))
	})
	require.Contains(t, logs.String(), "recover_checks_test.go", "the place")
	require.NotContains(t, logs.String(), clientText)

	p := newPipeline(&fakeControl{}, Config{}, slog.New(slog.DiscardHandler))
	t.Cleanup(p.stopNow)
	require.Same(t, p.panics, p.health.checks.panics)
}
