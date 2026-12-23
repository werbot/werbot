package kubeproxy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// series are the values of the metrics of reg about the commands of clusters.
func series(t *testing.T, reg *metrics.Registry) map[string]int64 {
	t.Helper()
	w := httptest.NewRecorder()
	reg.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	out := map[string]int64{}
	for l := range strings.Lines(w.Body.String()) {
		if name, v, ok := strings.Cut(strings.TrimSpace(l), " "); ok && strings.HasPrefix(name, "werbot_gateway_kubernetes_") {
			n, err := strconv.ParseInt(v, 10, 64)
			require.NoError(t, err)
			out[strings.TrimPrefix(name, "werbot_gateway_kubernetes_")] = n
		}
	}
	return out
}

// An operator sees that the gateway has nothing left: how much is held, how often a frame
// waited for it, and in one line which resource holds most, whose commands may be many and
// small beside the largest one, and whose clients may be the ones that send. Nothing of a
// user or a command is in it.
func TestHeldShortIsTold(t *testing.T) {
	t.Run("clusters", func(t *testing.T) { requireShortIsTold(t, (*execEnv).floodOutputs) })
	t.Run("clients", func(t *testing.T) { requireShortIsTold(t, (*execEnv).floodInputs) })
}

// floodOutputs starts n commands that write without end for clients that read nothing.
func (e *execEnv) floodOutputs(t *testing.T, f *tide, n int) {
	t.Helper()
	e.unread(t, rawSPDY, n)
	f.flow(t, int64(n))
}

// floodInputs starts n commands that wait for their approval, whose clients send without
// end.
func (e *execEnv) floodInputs(t *testing.T, f *tide, n int) {
	t.Helper()
	e.kids.opening = func(ctx context.Context, _ gateway.ChildRequest) error { <-ctx.Done(); return context.Cause(ctx) }
	for range n {
		c := rawSPDY(t, e.half())
		go f.pour(c)
	}
	f.flow(t, int64(n))
}

func requireShortIsTold(t *testing.T, pour func(e *execEnv, t *testing.T, f *tide, n int)) {
	t.Helper()
	const limit = 3 * (kubeproxy.MaxHeld - kubeproxy.FreeHeld)
	used := kubeproxy.SetHeld(t, limit)
	kubeproxy.SetEndGrace(t, 50*time.Millisecond)
	reg, lines := metrics.NewRegistry(), &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(lines, nil)) // locks itself; read once nothing writes
	small, large := uuid.New(), uuid.New()
	flood := func(id uuid.UUID, name string, pour func(e *execEnv, t *testing.T, f *tide, n int), commands int) *execEnv {
		f := newTide()
		e := newExecEnvOf(t, func(e *execEnv, t *testing.T, ctx context.Context) {
			e.session.Metrics, e.session.Log = reg, log
			e.session.Resource.ID, e.session.Resource.Name = id, name
			e.overHTTP(t, ctx)
		}, flooded(f))
		e.kids.forget = true
		pour(e, t, f, commands)
		still(t, f.sent.Load)
		return e
	}
	one := flood(small, "small", (*execEnv).floodOutputs, 1)
	got := series(t, reg)
	require.Equal(t, []int64{used(), 0}, []int64{got["held_bytes"], got["held_waits_total"]}, "its own limit is none of the gateway")
	require.Positive(t, used())
	many := flood(large, "large", pour, 4)
	require.LessOrEqual(t, used(), int64(limit))
	got = series(t, reg)
	require.Equal(t, used(), got["held_bytes"])
	require.Positive(t, got["held_waits_total"])

	for _, e := range []*execEnv{one, many} {
		e.end(reason("terminated"))
	}
	one.half().requireEnded(t, 3*time.Second)
	for range 4 {
		many.half().requireEnded(t, 3*time.Second)
	}
	requireGivenBack(t, used)
	require.Zero(t, series(t, reg)["held_bytes"])
	require.Zero(t, kubeproxy.HeldBy())

	var line map[string]any
	require.Equal(t, 1, strings.Count(lines.String(), "\n"), "once a minute: %s", lines)
	require.NoError(t, json.Unmarshal(lines.Bytes(), &line))
	held := line["resource_bytes"].(float64)
	require.Greater(t, held, float64(limit/3))
	delete(line, "time")
	delete(line, "resource_bytes")
	delete(line, "held_bytes")
	require.Equal(t, map[string]any{
		"level": "WARN", "msg": "kubernetes: the memory for unread data of exec and attach is used up, commands wait until it is read",
		"limit_bytes": float64(limit), "resource_id": large.String(), "resource": "large",
	}, line)
}
