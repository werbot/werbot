package export

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"

	"github.com/werbot/werbot/sdk"
	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

// CoreKinds are the sink kinds of the core: webhook, syslog and otlp. Their
// config and secret are the stored JSON of Config and Secret, opened by
// Open as in phase 3.
func CoreKinds() []sdk.AuditSinkKind {
	kind := func(name string, formats ...string) sdk.AuditSinkKind {
		return sdk.AuditSinkKind{Kind: name, Formats: formats, MaxBatch: defaultMaxBatch, MaxBatchBytes: defaultMaxBatchBytes, Timeout: DeliveryTimeout,
			Validate: func(config json.RawMessage, secret []byte) error { return coreValidate(name, config, secret) },
			Deliver: func(ctx context.Context, sc sdkaudit.SinkConfig, recs []sdkaudit.Record) error {
				return coreDeliver(ctx, name, sc, recs)
			}}
	}
	return []sdk.AuditSinkKind{kind("webhook", "ocsf", "native"), kind("syslog", "ocsf", "native", "cef"), kind("otlp", "ocsf", "native")}
}

// coreConfig parses the stored JSON of a core sink; a failure is ErrConfig
// or ErrSecret, never the input.
func coreConfig(kind string, config json.RawMessage, secret []byte) (SinkConfig, error) {
	cfg := SinkConfig{Kind: kind}
	if json.Unmarshal(config, &cfg.Config) != nil {
		return SinkConfig{}, ErrConfig
	}
	if len(secret) > 0 && json.Unmarshal(secret, &cfg.Secret) != nil {
		return SinkConfig{}, ErrSecret
	}
	return cfg, nil
}

// coreValidate checks a core sink by the rules delivery uses (Open) plus the
// API rules of the Sinks service.
func coreValidate(kind string, config json.RawMessage, secret []byte) error {
	cfg, err := coreConfig(kind, config, secret)
	if err != nil {
		return err
	}
	if u, err := url.Parse(cfg.Config.URL); err == nil && u.User != nil {
		return errors.New("credentials in url are not allowed; use the secret")
	}
	if kind == "syslog" && !cfg.Config.TLS && cfg.Secret.ClientCertPEM != "" {
		return errors.New("a client certificate needs tls")
	}
	_, err = Open(cfg)
	return err
}

// coreDeliver opens a core sink from its stored JSON and delivers recs.
func coreDeliver(ctx context.Context, kind string, sc sdkaudit.SinkConfig, recs []Record) error {
	cfg, err := coreConfig(kind, sc.Config, sc.Secret)
	if err != nil {
		return err
	}
	s, err := Open(cfg)
	if err != nil {
		return err
	}
	return s.Deliver(ctx, recs)
}
