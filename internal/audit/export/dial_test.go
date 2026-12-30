package export

import (
	"crypto/x509"
	"strings"
	"testing"

	"github.com/werbot/werbot/sdk/sdktest/testca"
)

func TestOpenPlaintextLoopbackOnly(t *testing.T) {
	secret := Secret{Current: NewWebhookSecret()}
	for _, cfg := range []SinkConfig{
		{Kind: "webhook", Config: Config{URL: "http://10.0.0.5/hook"}, Secret: secret},
		{Kind: "webhook", Config: Config{URL: "http://sink.example.com/"}, Secret: secret},
		{Kind: "otlp", Config: Config{URL: "http://192.168.1.10:4318"}},
		{Kind: "syslog", Config: Config{Address: "192.168.1.10:514"}},
		{Kind: "syslog", Config: Config{Address: "syslog.example.com"}},
	} {
		if _, err := Open(cfg); err == nil || err.Error() != "plain-text sinks are allowed only on a loopback host" {
			t.Fatalf("Open(%+v) = %v, want the plain-text error", cfg.Config, err)
		}
	}
	for _, cfg := range []SinkConfig{
		{Kind: "webhook", Config: Config{URL: "http://127.0.0.1:8080/"}, Secret: secret},
		{Kind: "webhook", Config: Config{URL: "http://[::1]:8080/"}, Secret: secret},
		{Kind: "webhook", Config: Config{URL: "https://10.0.0.5/hook"}, Secret: secret},
		{Kind: "otlp", Config: Config{URL: "http://localhost:4318"}},
		{Kind: "syslog", Config: Config{Address: "localhost:514"}},
		{Kind: "syslog", Config: Config{Address: "127.0.0.2"}},
		{Kind: "syslog", Config: Config{Address: "192.168.1.10", TLS: true}},
	} {
		if _, err := Open(cfg); err != nil {
			t.Fatalf("Open(%+v) = %v, want nil", cfg.Config, err)
		}
	}
}

func TestOpenValidation(t *testing.T) {
	ca := testca.New(t)
	_, leafPEM := ca.Issue(t, x509.ExtKeyUsageClientAuth)
	certOnly, _, _ := strings.Cut(leafPEM, "-----BEGIN EC PRIVATE KEY")
	badSecret := "whsec_" + strings.Repeat("A", 8)
	for _, tc := range []struct {
		name, want string
		cfg        SinkConfig
	}{
		{"unknown kind", `unknown sink kind "kafka"`, SinkConfig{Kind: "kafka"}},
		{"webhook without url", "sink url must be https://host or http:// to a loopback host", SinkConfig{Kind: "webhook", Secret: Secret{Current: NewWebhookSecret()}}},
		{"webhook ftp url", "sink url must be https://host or http:// to a loopback host", SinkConfig{Kind: "webhook", Config: Config{URL: "ftp://127.0.0.1/"}, Secret: Secret{Current: NewWebhookSecret()}}},
		{"webhook bad secret", "sink secret cannot be opened", SinkConfig{Kind: "webhook", Config: Config{URL: "https://h/"}, Secret: Secret{Current: badSecret}}},
		{"webhook bad previous", "sink secret cannot be opened", SinkConfig{Kind: "webhook", Config: Config{URL: "https://h/"}, Secret: Secret{Current: NewWebhookSecret(), Previous: badSecret}}},
		{"webhook bad ca", "ca_pem holds no certificate", SinkConfig{Kind: "webhook", Config: Config{URL: "https://h/", CAPEM: "junk"}, Secret: Secret{Current: NewWebhookSecret()}}},
		{"syslog without address", "syslog address is required", SinkConfig{Kind: "syslog", Config: Config{TLS: true}}},
		{"syslog bad ca", "ca_pem holds no certificate", SinkConfig{Kind: "syslog", Config: Config{Address: "h", TLS: true, CAPEM: "junk"}}},
		{"syslog cert without key", "client certificate is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "h", TLS: true}, Secret: Secret{ClientCertPEM: certOnly}}},
		{"syslog small max_octets", "max_octets must be 0 or at least 480", SinkConfig{Kind: "syslog", Config: Config{Address: "h", TLS: true, MaxOctets: 100}}},
		{"otlp header newline", "headers are invalid", SinkConfig{Kind: "otlp", Config: Config{URL: "https://h"}, Secret: Secret{Headers: map[string]string{"Authorization": "Bearer t0k\r\nX: y"}}}},
		{"otlp header name", "headers are invalid", SinkConfig{Kind: "otlp", Config: Config{URL: "https://h"}, Secret: Secret{Headers: map[string]string{"bad name": "t0k"}}}},
		{"otlp header control", "headers are invalid", SinkConfig{Kind: "otlp", Config: Config{URL: "https://h"}, Secret: Secret{Headers: map[string]string{"X-Token": "t0k\x01"}}}},
		{"otlp header delete", "headers are invalid", SinkConfig{Kind: "otlp", Config: Config{URL: "https://h"}, Secret: Secret{Headers: map[string]string{"X-Token": "t0k\x7f"}}}},
		{"syslog empty port", "syslog address port is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "127.0.0.1:"}}},
		{"syslog named port", "syslog address port is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "h:syslog", TLS: true}}},
		{"syslog port 0", "syslog address port is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "h:0", TLS: true}}},
		{"syslog port too big", "syslog address port is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "h:65536", TLS: true}}},
	} {
		_, err := Open(tc.cfg)
		if err == nil || err.Error() != tc.want {
			t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
		if strings.Contains(err.Error(), "t0k") || strings.Contains(err.Error(), "BEGIN") || strings.Contains(err.Error(), badSecret) {
			t.Fatal("Open error holds secret input")
		}
	}
	if _, err := Open(SinkConfig{Kind: "syslog", Config: Config{Address: "h", TLS: true, CAPEM: ca.PEM}, Secret: Secret{ClientCertPEM: leafPEM}}); err != nil {
		t.Fatalf("valid syslog: %v", err)
	}
}
