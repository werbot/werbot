package export

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

// testKind is a module kind that accepts every config and delivers nothing.
func testKind(name string) sdk.AuditSinkKind {
	return sdk.AuditSinkKind{Kind: name, Feature: sdk.FeatureSIEM, Formats: []string{"ocsf", "native"},
		Validate: func(json.RawMessage, []byte) error { return nil },
		Deliver:  func(context.Context, sdkaudit.SinkConfig, []sdkaudit.Record) error { return nil }}
}

func TestRegistryAdd(t *testing.T) {
	r := NewRegistry(CoreKinds()...)
	require.NoError(t, r.Add(testKind("splunk_hec")), "positive control")
	k, ok := r.Lookup("splunk_hec")
	require.True(t, ok)
	assert.Equal(t, 500, k.MaxBatch, "MaxBatch 0 → 500")
	assert.Equal(t, 1048576, k.MaxBatchBytes, "MaxBatchBytes 0 → 1 MiB")
	assert.Equal(t, 15*time.Second, k.Timeout, "Timeout 0 → 15 s")
	longest := testKind("qradar")
	longest.Timeout, longest.MaxBatch = 5*time.Minute+30*time.Second, 1000
	require.NoError(t, r.Add(longest), "Timeout 5m30s is the bound")
	k, _ = r.Lookup("qradar")
	assert.Equal(t, 1000, k.MaxBatch, "a set limit stays")

	for _, tc := range []struct {
		name string
		edit func(*sdk.AuditSinkKind)
	}{
		{"Splunk", nil}, {"", nil}, {strings.Repeat("a", 33), nil}, {"9lives", nil},
		{"no_formats", func(k *sdk.AuditSinkKind) { k.Formats = nil }},
		{"xml_format", func(k *sdk.AuditSinkKind) { k.Formats = []string{"xml"} }},
		{"nil_validate", func(k *sdk.AuditSinkKind) { k.Validate = nil }},
		{"nil_deliver", func(k *sdk.AuditSinkKind) { k.Deliver = nil }},
		{"negative_timeout", func(k *sdk.AuditSinkKind) { k.Timeout = -time.Nanosecond }},
		{"long_timeout", func(k *sdk.AuditSinkKind) { k.Timeout = 5*time.Minute + 31*time.Second }},
		{"negative_batch", func(k *sdk.AuditSinkKind) { k.MaxBatch = -1 }},
		{"negative_bytes", func(k *sdk.AuditSinkKind) { k.MaxBatchBytes = -1 }},
		{"negative_age", func(k *sdk.AuditSinkKind) { k.MaxEventAge = -time.Hour }},
	} {
		k := testKind(tc.name)
		if tc.edit != nil {
			tc.edit(&k)
		}
		err := r.Add(k)
		require.Error(t, err, tc.name)
		assert.True(t, strings.HasPrefix(err.Error(), `sdk: invalid audit sink kind "`+tc.name+`": `), "%s: %v", tc.name, err)
		_, ok := r.Lookup(tc.name)
		assert.False(t, ok, "%s: a refused kind is not added", tc.name)
	}

	for _, name := range []string{"webhook", "splunk_hec"} {
		require.EqualError(t, r.Add(testKind(name)), `sdk: duplicate audit sink kind "`+name+`"`)
	}
	k, _ = r.Lookup("webhook")
	assert.Empty(t, k.Feature, "a duplicate never replaces the core kind")

	var names []string
	for _, k := range r.List() {
		names = append(names, k.Kind)
	}
	assert.Equal(t, []string{"otlp", "qradar", "splunk_hec", "syslog", "webhook"}, names)
}

func TestNewRegistryPanics(t *testing.T) {
	assert.NotPanics(t, func() { NewRegistry(CoreKinds()...) }, "positive control")
	assert.PanicsWithValue(t, `sdk: duplicate audit sink kind "webhook"`, func() { NewRegistry(append(CoreKinds(), CoreKinds()[0])...) })
}
