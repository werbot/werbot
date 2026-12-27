// Package siteconnector is the gateway connector of the site type: a
// web application behind the gateway. Its http sessions are served from the
// apps domain by the pipeline (Handler); a stream session serves the
// application's requests on the client's byte stream (Serve), both through
// the credential-injecting reverse proxy of httpproxy.
package siteconnector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/connector/site/sitequery"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/httpproxy"
	"github.com/werbot/werbot/internal/gateway/httpstream"
	"github.com/werbot/werbot/internal/platform/logging"
)

const (
	maxHeaderBytes    = 64 << 10
	readHeaderTimeout = 30 * time.Second
)

func init() { gateway.RegisterConnector(New()) }

// Connector serves site sessions.
type Connector struct{}

// New is the site connector.
func New() *Connector { return &Connector{} }

// Type is the registry name of the type.
func (*Connector) Type() string { return site.TypeName }

// Kinds are the session kinds of a site: pipeline http and a byte stream.
func (*Connector) Kinds() []gateway.Kind { return []gateway.Kind{gateway.KindHTTP, gateway.KindStream} }

// DialsTarget marks the connector: the pipeline checks the upstream address
// of the resource against the guard before the session starts. The
// connector reaches it only through Session.Dial.
func (*Connector) DialsTarget() {}

// FiltersOutput marks the body of every answer as passing the session's output
// filter whole; the proxy refuses an answer that cannot.
func (*Connector) FiltersOutput() {}

// Handler is the proxy of the session to its upstream; Run closes it when the
// session ends.
func (*Connector) Handler(ctx context.Context, s *gateway.Session) (http.Handler, error) {
	return newProxy(ctx, s)
}

// Serve of an http session only waits for its end: requests reach Handler.
// Of a stream session it serves the requests that come on s.Stream.
func (c *Connector) Serve(ctx context.Context, s *gateway.Session) error {
	if s.Kind == gateway.KindHTTP {
		<-ctx.Done()
		return nil
	}
	p, err := newProxy(ctx, s)
	if err != nil {
		return err
	}
	defer p.Close() //nolint:errcheck // always nil
	srv := &http.Server{Handler: p, MaxHeaderBytes: maxHeaderBytes, ReadHeaderTimeout: readHeaderTimeout,
		ErrorLog: logging.HTTP(cmp.Or(s.Log, slog.Default()), s.Secret.Redact)}
	return httpstream.Serve(ctx, s.Stream, srv)
}

// newProxy builds the proxy of the session's resource, with the Guard that
// checks each of its requests. The errors name no credential.
func newProxy(ctx context.Context, s *gateway.Session) (*httpproxy.Proxy, error) {
	var c sitev1.Config
	if err := protojson.Unmarshal(s.Resource.Config, &c); err != nil {
		return nil, errors.New("site: bad resource config")
	}
	if err := site.Validate(&c); err != nil {
		return nil, err
	}
	classifier, ok := sitequery.ForPreset(c.GetPreset())
	if !ok {
		return nil, fmt.Errorf("site: unknown preset %q", c.GetPreset())
	}
	cfg, err := proxyConfig(ctx, s, &c)
	if err != nil {
		return nil, err
	}
	preset, _ := site.PresetOf(&c) // without one nobody is signed in, no field is masked and there is no budget
	if err := signOn(&cfg, preset, &c, s); err != nil {
		return nil, err
	}
	cfg.Hooks, cfg.BodyField, cfg.MaskJSON = gateway.HooksFrom(ctx), classifier.BodyField, preset.MaskJSON
	cfg.Budget = httpproxy.SharedLimiter(s.Resource.ID, httpproxy.Budget(preset.Budget))
	// The presets share operation texts, not classes: each has its own cache.
	cfg.Guard = dbproxy.NewGuard(s, cfg.Hooks, dbproxy.GuardConfig{Type: site.TypeName, Cache: "site:" + c.GetPreset(),
		Dialect: classifier, Metrics: s.Metrics})
	p, err := httpproxy.New(s, cfg)
	if err != nil {
		cfg.Guard.Close()
		return nil, err
	}
	return p, nil
}

// proxyConfig is the proxy's configuration of a validated resource config
// and the session's credential.
func proxyConfig(ctx context.Context, s *gateway.Session, c *sitev1.Config) (httpproxy.Config, error) {
	u, err := site.Upstream(c)
	if err != nil {
		return httpproxy.Config{}, err
	}
	tc, err := httpproxy.UpstreamTLS(u, c.GetCaPem(), c.GetTlsSkipVerify(), s.Secret)
	if err != nil {
		return httpproxy.Config{}, err
	}
	cfg := httpproxy.Config{
		Upstream: u, TLS: tc, Injection: httpproxy.InjectionFor(s.Secret),
		PassAuthorization: c.GetPassAuthorization(), LogBodies: c.GetLogBodies(), AllowWebSocket: c.GetAllowWebsocket(),
	}
	if site.UsesJWT(c) {
		fetch := gateway.HooksFrom(ctx).Assertion
		if fetch == nil {
			return httpproxy.Config{}, errors.New("site: jwt needs the assertion hook")
		}
		cfg.JWT, cfg.Assertion = true, gateway.NewAssertion(fetch)
	}
	return cfg, nil
}
