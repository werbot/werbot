package modules

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

type callFn = func(ctx context.Context, gw sdk.GatewayCaller, req []byte) ([]byte, error)

// callModule is module dyncreds (feature dynamic_db_users) whose Init
// registers fn for each method.
func callModule(fns map[string]callFn) sdk.Module {
	return sdk.Module{Name: "dyncreds", Features: []sdk.Feature{sdk.FeatureDynamicDBUsers}, Init: func(_ context.Context, h sdk.Host) error {
		for method, fn := range fns {
			h.HandleGatewayCall(method, fn)
		}
		return nil
	}}
}

// callsHost is the initialized host of mods with the license g; its logs
// go to logs.
func callsHost(t *testing.T, g grants, reg *metrics.Registry, logs *bytes.Buffer, mods ...sdk.Module) *Host {
	t.Helper()
	h := New(Config{Metrics: reg, Logger: slog.New(slog.NewTextHandler(logs, nil)), Mutating: map[string]bool{}, Grant: g.fn,
		Subscribe: func(string, string, func(context.Context, string)) {}}, mods)
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	return h
}

// caller is a gateway of some organization.
var caller = sdk.GatewayCaller{OrgID: uuid.New()}

var licensed = grants{sdk.FeatureDynamicDBUsers: {Enforce: true, Configure: true}}

// TestGatewayCallRoutes: a call reaches the module's fn with the caller and
// the payload, and its answer comes back; calls are counted by method and code.
func TestGatewayCallRoutes(t *testing.T) {
	var got sdk.GatewayCaller
	reg := metrics.NewRegistry()
	h := callsHost(t, licensed, reg, &bytes.Buffer{}, callModule(map[string]callFn{
		"dyncreds.ping": func(_ context.Context, gw sdk.GatewayCaller, req []byte) ([]byte, error) {
			got = gw
			return append([]byte("pong:"), req...), nil
		}}))
	gw := sdk.GatewayCaller{OrgID: uuid.New(), PoolID: uuid.New(), InstanceID: uuid.New()}
	out, err := h.Call(t.Context(), gw, "dyncreds.ping", []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, "pong:x", string(out))
	assert.Equal(t, gw, got)
	_, _ = h.Call(t.Context(), gw, "dyncreds.nope", nil)
	body := scrape(t, reg)
	assert.Contains(t, body, `werbot_tunnel_module_calls_total{method="dyncreds.ping",code="ok"} 1`)
	assert.Contains(t, body, `werbot_tunnel_module_calls_total{method="unknown",code="unimplemented"} 1`, "unknown methods share one label")
}

func TestModuleCallUnknownMethod(t *testing.T) {
	h := callsHost(t, licensed, metrics.NewRegistry(), &bytes.Buffer{}, callModule(map[string]callFn{
		"dyncreds.ping": func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) { return nil, nil }}))
	_, err := h.Call(t.Context(), caller, "dyncreds.ping", nil)
	require.NoError(t, err, "positive control")
	_, err = h.Call(t.Context(), caller, "dyncreds.nope", nil)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
	assert.ErrorContains(t, err, "unknown module call dyncreds.nope")
	_, err = (*Host)(nil).Call(t.Context(), caller, "dyncreds.ping", nil)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err), "a server without the module host knows no call")
}

// TestModuleCallUnlicensed: without a grant of the module's feature the call
// is refused and fn never runs; with it, it runs.
func TestModuleCallUnlicensed(t *testing.T) {
	var calls atomic.Int64
	mod := callModule(map[string]callFn{"dyncreds.ping": func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) {
		calls.Add(1)
		return nil, nil
	}})
	_, err := callsHost(t, licensed, metrics.NewRegistry(), &bytes.Buffer{}, mod).Call(t.Context(), caller, "dyncreds.ping", nil)
	require.NoError(t, err, "positive control")
	require.EqualValues(t, 1, calls.Load())

	for name, g := range map[string]grants{"none": {}, "other feature": {sdk.FeatureRotation: {Enforce: true, Configure: true}}} {
		_, err := callsHost(t, g, metrics.NewRegistry(), &bytes.Buffer{}, mod).Call(t.Context(), caller, "dyncreds.ping", nil)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), name)
		assert.ErrorContains(t, err, "feature not licensed", name)
	}
	assert.EqualValues(t, 1, calls.Load(), "fn not called without a grant")
	expired := grants{sdk.FeatureDynamicDBUsers: {Enforce: true}}
	_, err = callsHost(t, expired, metrics.NewRegistry(), &bytes.Buffer{}, mod).Call(t.Context(), caller, "dyncreds.ping", nil)
	require.NoError(t, err, "an expired grant keeps the calls working")
}

// TestModuleCallErrors: a connect error passes as it is; any other error, a
// panic and an answer over 1 MiB are Internal "module call failed" without
// the detail, which goes to the log with the method, never the payload; a
// call after a panic works.
func TestModuleCallErrors(t *testing.T) {
	const detail = "db: detail-marker"
	const payload = "payload-marker"
	var logs bytes.Buffer
	h := callsHost(t, licensed, metrics.NewRegistry(), &logs, callModule(map[string]callFn{
		"dyncreds.typed": func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("x"))
		},
		"dyncreds.plain": func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) { return nil, errors.New(detail) },
		"dyncreds.boom":  func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) { panic(detail) },
		"dyncreds.big": func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) {
			return bytes.Repeat([]byte{1}, 1<<20+1), nil
		},
		"dyncreds.max": func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) {
			return bytes.Repeat([]byte{1}, 1<<20), nil
		},
	}))
	call := func(method string) error {
		_, err := h.Call(t.Context(), caller, method, []byte(payload))
		return err
	}
	require.NoError(t, call("dyncreds.max"), "1 MiB is allowed")
	err := call("dyncreds.typed")
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, "failed_precondition: x", err.Error())
	for _, method := range []string{"dyncreds.plain", "dyncreds.boom", "dyncreds.big"} {
		err := call(method)
		assert.Equal(t, connect.CodeInternal, connect.CodeOf(err), method)
		assert.Equal(t, "internal: module call failed", err.Error(), method)
	}
	require.NoError(t, call("dyncreds.max"), "a call after a panic works")
	assert.Contains(t, logs.String(), "method=dyncreds.plain")
	assert.Contains(t, logs.String(), "method=dyncreds.boom")
	assert.Contains(t, logs.String(), detail, "the failure is logged for the operator")
	assert.NotContains(t, logs.String(), payload, "no payload in the log")
}

func TestHandleGatewayCallRules(t *testing.T) {
	fn := func(context.Context, sdk.GatewayCaller, []byte) ([]byte, error) { return nil, nil }
	initWith := func(methods ...string) func() {
		return func() {
			mod := sdk.Module{Name: "dyncreds", Init: func(_ context.Context, h sdk.Host) error {
				for _, m := range methods {
					h.HandleGatewayCall(m, fn)
				}
				return nil
			}}
			_ = New(Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}}, []sdk.Module{mod}).Init(t.Context(), http.NewServeMux(), nil)
		}
	}
	require.NotPanics(t, initWith("dyncreds.ping", "dyncreds.a_1"), "positive control")
	assert.PanicsWithValue(t, `sdk: gateway call "rotation.begin" must start with "dyncreds."`, initWith("rotation.begin"))
	assert.PanicsWithValue(t, `sdk: gateway call "dyncreds" must start with "dyncreds."`, initWith("dyncreds"))
	assert.PanicsWithValue(t, `sdk: gateway call "dyncreds.Ping" must start with "dyncreds."`, initWith("dyncreds.Ping"))
	assert.PanicsWithValue(t, `sdk: gateway call "dyncreds.`+strings.Repeat("a", 65)+`" must start with "dyncreds."`,
		initWith("dyncreds."+strings.Repeat("a", 65)))
	assert.PanicsWithValue(t, `sdk: gateway call "dyncreds.ping" already registered`, initWith("dyncreds.ping", "dyncreds.ping"))

	var host sdk.Host
	mod := sdk.Module{Name: "dyncreds", Init: func(_ context.Context, h sdk.Host) error { host = h; return nil }}
	require.NoError(t, New(Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}}, []sdk.Module{mod}).Init(t.Context(), http.NewServeMux(), nil))
	assert.PanicsWithValue(t, "sdk: HandleGatewayCall called outside Init", func() { host.HandleGatewayCall("dyncreds.late", fn) })
	nilFn := func() {
		m := sdk.Module{Name: "dyncreds", Init: func(_ context.Context, h sdk.Host) error { h.HandleGatewayCall("dyncreds.ping", nil); return nil }}
		_ = New(Config{Logger: slog.New(slog.DiscardHandler), Mutating: map[string]bool{}}, []sdk.Module{m}).Init(t.Context(), http.NewServeMux(), nil)
	}
	assert.PanicsWithValue(t, `sdk: nil handler for gateway call "dyncreds.ping"`, nilFn)
}
