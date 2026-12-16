package export

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

// Sink delivers one batch in order; nil means the receiver has every record.
type Sink interface {
	Deliver(ctx context.Context, batch []Record) error
}

// Config is the non-secret part of a sink (audit_sink.config).
type Config struct {
	URL       string `json:"url,omitempty"`       // webhook, otlp
	Address   string `json:"address,omitempty"`   // syslog host[:port], port 6514 by default
	CAPEM     string `json:"ca_pem,omitempty"`    // pins the server CA; empty → system roots
	TLS       bool   `json:"tls,omitzero"`        // syslog; false only on a loopback host
	MaxOctets int    `json:"max_octets,omitzero"` // syslog frame cap; 0 → 8192
}

// Secret is the sealed part of a sink: the webhook signing secrets, the
// syslog client certificate and key, the OTLP headers.
type Secret struct {
	Current       string            `json:"current,omitempty"`
	Previous      string            `json:"previous,omitempty"`
	PreviousUntil time.Time         `json:"previous_until,omitzero"`
	ClientCertPEM string            `json:"client_cert_pem,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
}

// SinkConfig is everything Open needs; Kind is webhook, syslog or otlp.
type SinkConfig struct {
	Kind   string
	Config Config
	Secret Secret
}

// DeliveryTimeout bounds one Deliver: dial, handshake, request or frames.
// The callers of Deliver set it on ctx; the dialer and the TLS handshake
// carry it too.
const DeliveryTimeout = 15 * time.Second

// ErrGone is a 410 answer: the receiver asks never to be called again.
var ErrGone = errors.New("sink gone: 410")

// RetryAfterError is a 429 or 503 answer with Retry-After in seconds.
type RetryAfterError = sdkaudit.RetryAfterError

// Fixed texts for configs and secrets that do not parse: errors never hold
// the input (Ruling G10).
var (
	ErrConfig  = errors.New("sink config cannot be opened")
	ErrSecret  = errors.New("sink secret cannot be opened")
	errHeaders = errors.New("headers are invalid")
)

// Open checks cfg and returns its sink; a config or secret that cannot be
// used is an error, so the sink delivers nothing (fail closed).
func Open(cfg SinkConfig) (Sink, error) {
	switch cfg.Kind {
	case "webhook":
		return openWebhook(cfg.Config, cfg.Secret)
	case "syslog":
		return openSyslog(cfg.Config, cfg.Secret)
	case "otlp":
		return openOTLP(cfg.Config, cfg.Secret)
	}
	return nil, fmt.Errorf("unknown sink kind %q", cfg.Kind)
}

// syslogSink sends through sdkaudit.SendSyslog, the syslog transport every
// syslog-based kind shares.
type syslogSink struct{ cfg sdkaudit.SyslogConfig }

func openSyslog(c Config, s Secret) (Sink, error) {
	cfg := sdkaudit.SyslogConfig{Address: c.Address, CAPEM: c.CAPEM, TLS: c.TLS, MaxOctets: c.MaxOctets, ClientCertPEM: s.ClientCertPEM}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return syslogSink{cfg: cfg}, nil
}

func (s syslogSink) Deliver(ctx context.Context, batch []Record) error {
	return sdkaudit.SendSyslog(ctx, s.cfg, batch)
}

// send runs req and maps the answer; the URL (it may hold a token) and the
// response body never reach the error.
func send(c *http.Client, req *http.Request, kind string) error {
	resp, err := c.Do(req)
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return fmt.Errorf("%s: %w", kind, err)
	}
	_ = resp.Body.Close()
	switch code := resp.StatusCode; {
	case code >= 200 && code < 300:
		return nil
	case code == http.StatusGone:
		return ErrGone
	case code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable:
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
			return &RetryAfterError{After: time.Duration(min(s, 86400)) * time.Second}
		}
	}
	return fmt.Errorf("%s: status %d", kind, resp.StatusCode)
}
