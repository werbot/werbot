package modules

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/sdk"
	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

// sinkKind is a kind of feature f that accepts every config.
func sinkKind(kind string, f sdk.Feature) sdk.AuditSinkKind {
	return sdk.AuditSinkKind{Kind: kind, Feature: f, Formats: []string{"ocsf"},
		Validate: func(json.RawMessage, []byte) error { return nil },
		Deliver:  func(context.Context, sdkaudit.SinkConfig, []sdkaudit.Record) error { return nil }}
}

// sinkModule "m" of feature siem adds kinds in Init and keeps its Host in *h.
func sinkModule(h *sdk.Host, kinds ...sdk.AuditSinkKind) sdk.Module {
	return sdk.Module{Name: "m", Features: []sdk.Feature{sdk.FeatureSIEM}, Init: func(_ context.Context, host sdk.Host) error {
		if h != nil {
			*h = host
		}
		for _, k := range kinds {
			host.AddAuditSink(k)
		}
		return nil
	}}
}

func TestAddAuditSink(t *testing.T) {
	reg := export.NewRegistry(export.CoreKinds()...)
	newTestHost(t, Config{AuditSinks: reg}, grants{}, sinkModule(nil, sinkKind("splunk_hec", sdk.FeatureSIEM)))
	k, ok := reg.Lookup("splunk_hec")
	require.True(t, ok, "added in Init whatever the grant")
	assert.Equal(t, sdk.FeatureSIEM, k.Feature)
	assert.Equal(t, 500, k.MaxBatch, "registry defaults apply")
}

func TestAddAuditSinkOutsideInit(t *testing.T) {
	reg := export.NewRegistry(export.CoreKinds()...)
	var h sdk.Host
	newTestHost(t, Config{AuditSinks: reg}, grants{}, sinkModule(&h))
	assert.PanicsWithValue(t, "sdk: AddAuditSink called outside Init", func() { h.AddAuditSink(sinkKind("elastic", sdk.FeatureSIEM)) })
	_, ok := reg.Lookup("elastic")
	assert.False(t, ok)
}

func TestAddAuditSinkDuplicate(t *testing.T) {
	add := func(kinds ...sdk.AuditSinkKind) func() {
		return func() {
			newTestHost(t, Config{AuditSinks: export.NewRegistry(export.CoreKinds()...)}, grants{}, sinkModule(nil, kinds...))
		}
	}
	assert.NotPanics(t, add(sinkKind("elastic", sdk.FeatureSIEM)), "positive control")
	assert.PanicsWithValue(t, `sdk: duplicate audit sink kind "webhook"`, add(sinkKind("webhook", sdk.FeatureSIEM)))
	assert.PanicsWithValue(t, `sdk: duplicate audit sink kind "elastic"`, add(sinkKind("elastic", sdk.FeatureSIEM), sinkKind("elastic", sdk.FeatureSIEM)))
	assert.PanicsWithValue(t, `sdk: duplicate audit sink kind "syslog"`, func() {
		newTestHost(t, Config{}, grants{}, sinkModule(nil, sinkKind("syslog", sdk.FeatureSIEM)))
	}, "a host without a registry still keeps the core kinds")
	defer func() {
		r := recover()
		require.NotNil(t, r)
		assert.True(t, strings.HasPrefix(r.(string), `sdk: invalid audit sink kind "Splunk": `), r)
	}()
	add(sinkKind("Splunk", sdk.FeatureSIEM))()
}

func TestAddAuditSinkForeignFeature(t *testing.T) {
	reg := export.NewRegistry(export.CoreKinds()...)
	add := func(kind string, f sdk.Feature) func() {
		return func() { newTestHost(t, Config{AuditSinks: reg}, grants{}, sinkModule(nil, sinkKind(kind, f))) }
	}
	assert.NotPanics(t, add("elastic", sdk.FeatureSIEM), "positive control: the module's own feature")
	assert.PanicsWithValue(t, `sdk: audit sink feature "itsm" not in module "m"`, add("datadog", sdk.FeatureITSM))
	assert.PanicsWithValue(t, `sdk: audit sink feature "" not in module "m"`, add("datadog", ""))
	_, ok := reg.Lookup("datadog")
	assert.False(t, ok, "a refused kind is not added")
}
