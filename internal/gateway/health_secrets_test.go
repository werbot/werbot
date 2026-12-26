package gateway

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/secrets"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// The prober checks each store the probed resources reference once a pass,
// with Ping only: a failing store marks its resources not ok with the store
// refusal text, whatever their TCP probe said; a resource without a store
// keeps its TCP result.
func TestHealthReportsStoreUnavailable(t *testing.T) {
	d := &dialLog{fail: map[string]error{"10.0.0.3:22": errors.New("connection refused")}}
	h, _ := healthEnv(d.dial, hres(1, "hprobe", "10.0.0.1"), hres(2, "hprobe", "10.0.0.2"), hres(3, "hprobe", "10.0.0.3"),
		hres(4, "hprobe", "10.0.0.4"), hres(5, "hprobe", "10.0.0.5"))
	h.stores = secrets.New(&fakeControl{}, noDial, false, metrics.NewRegistry(), nil, nil)
	main, mainFake := testStore(t, valueMarker, uid(1), uid(2), uid(3))
	other, otherFake := testStore(t, valueMarker, uid(4))
	other.Name = "other"
	h.stores.Update([]*gatewayv1.SecretStore{main, other})
	mainFake.set(func(f *storeFake) { f.pingErr = errors.New("vault sys/health status 503") })

	results := func() map[uuid.UUID]*gatewayv1.ResourceHealth {
		require.True(t, h.pass(t.Context(), uid(0), nil))
		out := map[uuid.UUID]*gatewayv1.ResourceHealth{}
		for _, r := range h.take() {
			out[uuid.MustParse(r.GetResourceId())] = r
		}
		return out
	}
	got := results()
	for _, n := range []int{1, 2, 3} {
		require.False(t, got[uid(n)].GetOk(), n)
		require.Equal(t, "credential store unavailable", got[uid(n)].GetError(), n)
	}
	require.True(t, got[uid(4)].GetOk(), "its store answers")
	require.True(t, got[uid(5)].GetOk(), "no store: TCP only")
	for _, f := range []*storeFake{mainFake, otherFake} {
		fetches, pings := f.counts()
		require.Equal(t, 1, pings, "one Ping per store and pass")
		require.Zero(t, fetches, "health never reads a value")
	}

	mainFake.set(func(f *storeFake) { f.pingErr = nil })
	got = results()
	require.True(t, got[uid(1)].GetOk())
	require.False(t, got[uid(3)].GetOk(), "the TCP failure stays once the store answers")
	require.NotEqual(t, "credential store unavailable", got[uid(3)].GetError())
}

// A prober without stores (no pipeline) checks targets only.
func TestHealthWithoutStores(t *testing.T) {
	h, _ := healthEnv((&dialLog{}).dial, hres(1, "hprobe", "10.0.0.1"))
	require.True(t, h.pass(t.Context(), uid(0), nil))
	require.True(t, h.take()[0].GetOk())
}

func noDial(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no dial") }

// A resource on the server's own host keeps that reason, and is logged with
// it, while its secret store fails too.
func TestHealthStoreKeepsLocalTarget(t *testing.T) {
	h, _, log := localHealthEnv(t, true, hres(1, "hprobe", "127.0.0.1"))
	h.stores = secrets.New(&fakeControl{}, noDial, false, metrics.NewRegistry(), nil, nil)
	st, f := testStore(t, valueMarker, uid(1))
	h.stores.Update([]*gatewayv1.SecretStore{st})
	f.set(func(f *storeFake) { f.pingErr = errors.New("down") })
	h.pass(t.Context(), uid(0), nil)
	require.Equal(t, wantLocalHealth, h.take()[0].GetError())
	require.Contains(t, log.String(), "resource=r1 ")
}
