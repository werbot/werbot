package export

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sdkaudit "github.com/werbot/werbot/sdk/audit"
	"github.com/werbot/werbot/sdk/sdktest/testca"
)

func TestCoreKindsShape(t *testing.T) {
	want := map[string][]string{"webhook": {"ocsf", "native"}, "syslog": {"ocsf", "native", "cef"}, "otlp": {"ocsf", "native"}}
	kinds := NewRegistry(CoreKinds()...).List() // the limits are the registry defaults
	require.Len(t, kinds, len(want))
	for _, k := range kinds {
		assert.Equal(t, want[k.Kind], k.Formats, k.Kind)
		assert.Empty(t, k.Feature, k.Kind)
		assert.Zero(t, k.MaxEventAge, k.Kind)
		assert.Equal(t, 500, k.MaxBatch, k.Kind)
		assert.Equal(t, 1048576, k.MaxBatchBytes, k.Kind)
		assert.Equal(t, 15*time.Second, k.Timeout, k.Kind)
		assert.NotNil(t, k.Validate, k.Kind)
		assert.NotNil(t, k.Deliver, k.Kind)
	}
}

// TestCoreKindValidate: Validate of a core kind reads the stored JSON of
// export.Config and export.Secret and answers with the texts of the P3
// Sinks API; the texts never hold the input.
func TestCoreKindValidate(t *testing.T) {
	ca := testca.New(t)
	_, leafPEM := ca.Issue(t, x509.ExtKeyUsageClientAuth)
	certOnly, _, _ := strings.Cut(leafPEM, "-----BEGIN EC PRIVATE KEY")
	short := "whsec_" + "AAAAAAAAAAAAAAAAAAAAAA==" // 16 bytes
	kinds := NewRegistry(CoreKinds()...)
	js := func(v any) []byte { b, _ := json.Marshal(v); return b }
	for _, tc := range []struct {
		name, kind, want string
		config, secret   []byte
	}{
		{"webhook ok", "webhook", "", js(Config{URL: "https://h/"}), js(Secret{Current: NewWebhookSecret()})},
		{"syslog ok", "syslog", "", js(Config{Address: "h", TLS: true, CAPEM: ca.PEM}), js(Secret{ClientCertPEM: leafPEM})},
		{"otlp ok", "otlp", "", js(Config{URL: "https://h"}), nil},
		{"webhook without url", "webhook", "sink url must be https://host or http:// to a loopback host", js(Config{}), js(Secret{Current: NewWebhookSecret()})},
		{"webhook userinfo", "webhook", "credentials in url are not allowed; use the secret", js(Config{URL: (&url.URL{Scheme: "https", Host: "h", User: url.UserPassword("u", "p0ss")}).String()}), js(Secret{Current: NewWebhookSecret()})},
		{"webhook short secret", "webhook", "sink secret cannot be opened", js(Config{URL: "https://h/"}), js(Secret{Current: short})},
		{"syslog without address", "syslog", "syslog address is required", js(Config{TLS: true}), nil},
		{"syslog bad ca", "syslog", "ca_pem holds no certificate", js(Config{Address: "h", TLS: true, CAPEM: "junk"}), nil},
		{"syslog cert without key", "syslog", "client certificate is invalid", js(Config{Address: "h", TLS: true}), js(Secret{ClientCertPEM: certOnly})},
		{"syslog cert without tls", "syslog", "a client certificate needs tls", js(Config{Address: "127.0.0.1"}), js(Secret{ClientCertPEM: leafPEM})},
		{"otlp bad header", "otlp", "headers are invalid", js(Config{URL: "https://h"}), js(Secret{Headers: map[string]string{"bad name": "p0ss"}})},
		{"config not json", "otlp", "sink config cannot be opened", []byte("p0ss"), nil},
		{"secret not json", "otlp", "sink secret cannot be opened", js(Config{URL: "https://h"}), []byte("p0ss")},
	} {
		k, ok := kinds.Lookup(tc.kind)
		require.True(t, ok, tc.kind)
		err := k.Validate(tc.config, tc.secret)
		if tc.want == "" {
			assert.NoError(t, err, tc.name)
			continue
		}
		require.EqualError(t, err, tc.want, tc.name)
		for _, secret := range []string{"p0ss", "BEGIN", short} {
			assert.NotContains(t, err.Error(), secret, tc.name)
		}
	}
}

// TestCoreKindsRefuseSpecialAddresses: every core kind dials through the
// sink network policy of sdk/audit (Ruling C11): unspecified, link-local and
// multicast addresses are refused before a connection.
func TestCoreKindsRefuseSpecialAddresses(t *testing.T) {
	kinds := NewRegistry(CoreKinds()...)
	js := func(v any) []byte { b, _ := json.Marshal(v); return b }
	deliver := func(kind string, config, secret []byte) error {
		k, ok := kinds.Lookup(kind)
		require.True(t, ok, kind)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		return k.Deliver(ctx, sdkaudit.SinkConfig{Config: config, Secret: secret}, recs(1))
	}
	srv, _ := receiver(t, http.StatusOK, nil)
	require.NoError(t, deliver("webhook", js(Config{URL: srv.URL}), js(Secret{Current: NewWebhookSecret()})), "positive control: loopback")
	for _, host := range []string{"169.254.169.254", "[fe80::1]", "0.0.0.0", "224.0.0.1", "[ff02::1]", "[::]"} {
		for kind, c := range map[string][2][]byte{
			"webhook": {js(Config{URL: "https://" + host + ":443/"}), js(Secret{Current: NewWebhookSecret()})},
			"otlp":    {js(Config{URL: "https://" + host + ":4318"}), nil},
			"syslog":  {js(Config{Address: host + ":6514", TLS: true}), nil},
		} {
			assert.ErrorContains(t, deliver(kind, c[0], c[1]), "is not allowed", "%s %s", kind, host)
		}
	}
}
