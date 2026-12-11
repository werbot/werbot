package modules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

func TestInitOrder(t *testing.T) {
	var order []string
	mod := func(name string, err error) sdk.Module {
		return sdk.Module{Name: name, Init: func(context.Context, sdk.Host) error { order = append(order, name); return err }}
	}
	cfg := Config{Grant: grants{}.fn, Mutating: map[string]bool{}}
	require.NoError(t, New(cfg, []sdk.Module{mod("b", nil), mod("a", nil)}).Init(t.Context(), http.NewServeMux(), nil))
	assert.Equal(t, []string{"a", "b"}, order)

	order = nil
	err := New(cfg, []sdk.Module{mod("b", errors.New("boom")), mod("a", nil), mod("c", nil)}).Init(t.Context(), http.NewServeMux(), nil)
	assert.EqualError(t, err, `module "b": init: boom`)
	assert.Equal(t, []string{"a", "b"}, order, "Init stops at the first error")
}

func TestModuleGrant(t *testing.T) {
	var hosts = map[string]sdk.Host{}
	keep := func(name string, f ...sdk.Feature) sdk.Module {
		return sdk.Module{Name: name, Features: f, Init: func(_ context.Context, h sdk.Host) error { hosts[name] = h; return nil }}
	}
	g := grants{sdk.FeatureSAML: {Enforce: true}, sdk.FeatureLDAP: {Enforce: true, Configure: true}}
	newTestHost(t, Config{}, g, keep("oss"), keep("saml", sdk.FeatureSAML), keep("both", sdk.FeatureSAML, sdk.FeatureLDAP), keep("none", sdk.FeatureSCIM))

	grant := func(name string) sdk.Grant { return hosts[name].(*module).grant() }
	assert.Equal(t, sdk.Grant{Enforce: true, Configure: true}, grant("oss"), "no features: always granted")
	assert.Equal(t, sdk.Grant{Enforce: true}, grant("saml"))
	assert.Equal(t, sdk.Grant{Enforce: true, Configure: true}, grant("both"), "OR over features")
	assert.Equal(t, sdk.Grant{}, grant("none"))
	assert.Equal(t, sdk.Grant{Enforce: true, Configure: true}, hosts["none"].License(sdk.FeatureLDAP), "License reads any feature")
}

// A module with only the deprecated Feature is gated by it, and Entitled
// follows License.
func TestLegacyFeatureGate(t *testing.T) {
	var h sdk.Host
	called := false
	legacy := sdk.Module{Name: "a", Feature: "ee", //nolint:staticcheck // the deprecated field under test
		Init: func(_ context.Context, host sdk.Host) error {
			h = host
			host.Handle("/werbot.ee.v1.TestService/", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
			return nil
		}}
	mux := newTestHost(t, Config{}, grants{}, legacy)
	rec := serve(t.Context(), mux, http.MethodPost, "/werbot.ee.v1.TestService/Get", "application/json")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.JSONEq(t, `{"code":"permission_denied","message":"feature not licensed"}`, rec.Body.String())
	assert.False(t, called)
	entitled := h.Entitled //nolint:staticcheck // the deprecated method under test
	assert.False(t, entitled("ee"))
	assert.Equal(t, h.License("ee").Enforce, entitled("ee"))

	mux = newTestHost(t, Config{}, grants{"ee": {Enforce: true}}, legacy)
	assert.Equal(t, http.StatusOK, serve(t.Context(), mux, http.MethodPost, "/werbot.ee.v1.TestService/Get", "application/json").Code)
	assert.True(t, called, "positive control: licensed")
	assert.True(t, h.Entitled("ee")) //nolint:staticcheck // the deprecated method under test
}

func TestSubscribeGated(t *testing.T) {
	var deliver func(context.Context, string)
	cfg := Config{Subscribe: func(module, channel string, fn func(context.Context, string)) {
		assert.Equal(t, "a", module)
		assert.Equal(t, "werbot_test_a", channel)
		deliver = fn
	}}
	var got []string
	g := grants{}
	var h sdk.Host
	newTestHost(t, cfg, g, sdk.Module{Name: "a", Features: []sdk.Feature{sdk.FeatureSAML}, Init: func(_ context.Context, host sdk.Host) error {
		h = host
		host.Subscribe("werbot_test_a", func(_ context.Context, p string) { got = append(got, p) })
		return nil
	}})
	deliver(t.Context(), "x")
	assert.Empty(t, got, "no grant: fn not called")
	g[sdk.FeatureSAML] = sdk.Grant{Enforce: true}
	deliver(t.Context(), "y")
	assert.Equal(t, []string{"y"}, got)
	assert.PanicsWithValue(t, "sdk: Subscribe called outside Init", func() { h.Subscribe("werbot_test_a", func(context.Context, string) {}) })
}

// A module job kind the workers already have (a core kind) fails Init with
// an error, not River's panic.
func TestInitRefusesTakenJobKind(t *testing.T) {
	workers := river.NewWorkers()
	river.AddWorkerArgs(workers, moduleArgs{kind: "license.check"}, &moduleWorker{}) // the core's
	mod := func(kind string) []sdk.Module {
		return []sdk.Module{{Name: "license", Init: func(_ context.Context, h sdk.Host) error {
			h.Jobs().AddWorker(kind, func(context.Context, json.RawMessage) error { return nil })
			return nil
		}}}
	}
	cfg := Config{Grant: grants{}.fn, Mutating: map[string]bool{}}
	require.NoError(t, New(cfg, mod("license.sync")).Init(t.Context(), http.NewServeMux(), workers), "positive control: a free kind")
	err := New(cfg, mod("license.check")).Init(t.Context(), http.NewServeMux(), workers)
	assert.EqualError(t, err, `module "license": init: sdk: job kind "license.check": worker for kind "license.check" is already registered`)
}
