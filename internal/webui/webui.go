// Package webui runs the werbot web role: the embedded UI plus a reverse proxy
// to the API server. It has no database access.
package webui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// Config is the validated werbot web configuration.
type Config struct {
	Addr           string         // WERBOT_WEB_ADDR, default ":8090"
	APIURL         string         // WERBOT_WEB_API_URL, required: http/https URL of the API server
	TrustedProxies []netip.Prefix // WERBOT_TRUSTED_PROXIES: comma-separated CIDRs; empty -> nil
	LogLevel       string         // WERBOT_LOG_LEVEL: debug|info|warn|error, default "info"
	LogFormat      string         // WERBOT_LOG_FORMAT: json|text, default "json"
	MetricsAddr    string         // WERBOT_METRICS_ADDR, default "" (metrics disabled)
}

// ConfigVars lists the environment variables LoadConfig reads.
func ConfigVars() []string {
	return []string{"WERBOT_WEB_ADDR", "WERBOT_WEB_API_URL", "WERBOT_TRUSTED_PROXIES", "WERBOT_LOG_LEVEL", "WERBOT_LOG_FORMAT", "WERBOT_METRICS_ADDR"}
}

// LoadConfig reads and validates configuration using getenv.
func LoadConfig(getenv func(string) string) (Config, error) {
	c := Config{
		Addr:        or(getenv("WERBOT_WEB_ADDR"), ":8090"),
		APIURL:      strings.TrimSuffix(getenv("WERBOT_WEB_API_URL"), "/"),
		MetricsAddr: getenv("WERBOT_METRICS_ADDR"),
	}
	if _, err := parseAPIURL(c.APIURL); err != nil {
		return Config{}, err
	}
	var err error
	if c.TrustedProxies, err = config.ParsePrefixes("WERBOT_TRUSTED_PROXIES", getenv("WERBOT_TRUSTED_PROXIES")); err != nil {
		return Config{}, err
	}
	if c.LogLevel, c.LogFormat, err = config.LoadLogging(getenv); err != nil {
		return Config{}, err
	}
	return c, nil
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func parseAPIURL(s string) (*url.URL, error) {
	if s == "" {
		return nil, errors.New("WERBOT_WEB_API_URL: required")
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("WERBOT_WEB_API_URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("WERBOT_WEB_API_URL: want http(s)://host, got %q", s)
	}
	return u, nil
}

// connectPrefix covers the core (/werbot.v1.) and module (/werbot.ee.v1.)
// Connect services.
const connectPrefix = "/werbot."

// apiPrefixes are the paths proxied to the API server: Connect, /api/, the
// OAuth authorization server of the CLI, the SAML identity provider and the SSH
// relay. TestWebProxiesServerPaths holds them against the routes of the server.
var apiPrefixes = []string{connectPrefix, "/api/", "/oauth/", "/.well-known/", "/saml/", "/v1/ssh/"}

// mcpPath is the remote MCP endpoint of the API server and installPath its
// gateway install script: each is proxied as this exact path only.
const (
	mcpPath     = "/mcp"
	installPath = "/install.sh"
)

// proxied reports whether path goes to the API server.
func proxied(path string) bool {
	return path == mcpPath || path == installPath || slices.ContainsFunc(apiPrefixes, func(p string) bool { return strings.HasPrefix(path, p) })
}

// ClientLimits are the times for a slow client. The API server has shorter ones and
// answers first; the proxy can pass that answer on when it no longer waits for the body.
var ClientLimits = httpserver.Limits{Body: 65 * time.Second, Gap: 35 * time.Second, Answer: 5 * time.Minute,
	Steady: func(r *http.Request) bool { return r.URL.Path == mcpPath }}

// protect refuses cross-origin changing requests to next. It trusts no origin:
// browsers call the API on the origin that served them the UI. /mcp passes,
// the API server checks its Origin itself.
func protect(next http.Handler) (http.Handler, error) {
	protected, err := httpserver.CrossOrigin(next)
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == mcpPath {
			next.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	}), nil
}

// Handler serves /healthz, /readyz, proxies apiPrefixes, /mcp and /install.sh to cfg.APIURL and
// serves the UI from ui for everything else.
func Handler(cfg Config, ui fs.FS, draining *atomic.Bool, reg *metrics.Registry, logger *slog.Logger) (http.Handler, error) {
	api, err := parseAPIURL(cfg.APIURL)
	if err != nil {
		return nil, err
	}
	upstreamErrors := reg.Counter("werbot_web_upstream_errors_total", "Proxied requests that failed to reach the API server")
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.Proxy = nil // web->server traffic (session cookies) never goes via HTTP_PROXY
	tr.MaxIdleConnsPerHost = 64
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(api)
			r.Out.Body = httpserver.WholeBody(r.Out)
			if ip := clientip.From(r.In.Context()); ip.IsValid() {
				r.Out.Header.Set("X-Forwarded-For", ip.String())
			}
		},
		Transport:     tr,
		ErrorLog:      slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil { // client went away: not an upstream failure
				return
			}
			upstreamErrors.Inc()
			logger.Warn("upstream error", "err", err, "path", r.URL.Path)
			// r is the outgoing request: its path carries the APIURL path prefix.
			if strings.HasPrefix(strings.TrimPrefix(r.URL.Path, api.Path), connectPrefix) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"code":"unavailable","message":"api unavailable"}`)
				return
			}
			http.Error(w, "api unavailable", http.StatusServiceUnavailable)
		},
	}
	spa := httpserver.SPA(ui)
	mux := http.NewServeMux()
	mux.Handle("/healthz", httpserver.Health())
	mux.Handle("/readyz", httpserver.Ready(func(context.Context) error { return nil }, draining))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			w.Header().Set("Allow", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if proxied(r.URL.Path) {
			proxy.ServeHTTP(w, r)
			return
		}
		spa.ServeHTTP(w, r)
	})
	protected, err := protect(mux)
	if err != nil {
		return nil, err
	}
	return httpserver.Pace(clientip.Middleware(cfg.TrustedProxies)(protected), ClientLimits), nil
}

// Run serves Handler on cfg.Addr (and /metrics on cfg.MetricsAddr when set)
// until ctx ends, then drains and shuts both down within 10s.
func Run(ctx context.Context, cfg Config, ui fs.FS, logger *slog.Logger) error {
	var draining atomic.Bool
	reg := metrics.NewRegistry()
	h, err := Handler(cfg, ui, &draining, reg, logger)
	if err != nil {
		return err
	}
	servers := []*http.Server{httpserver.New(cfg.Addr, h)}
	if cfg.MetricsAddr != "" {
		mmux := http.NewServeMux()
		mmux.Handle("/metrics", reg.Handler())
		servers = append(servers, httpserver.New(cfg.MetricsAddr, mmux))
	}
	lns, err := httpserver.Listen(servers)
	if err != nil {
		return err
	}
	errc := make(chan error, len(servers))
	for i, s := range servers {
		go func() { errc <- s.Serve(lns[i]) }()
	}
	api, _ := url.Parse(cfg.APIURL) // already validated by Handler
	logger.Info("web started", "addr", cfg.Addr, "api_url", api.Redacted(), "metrics_addr", cfg.MetricsAddr)

	select {
	case err = <-errc:
	case <-ctx.Done():
		draining.Store(true)
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for _, s := range servers {
		if serr := httpserver.Shutdown(sctx, s); serr != nil {
			logger.Error("server shutdown", "addr", s.Addr, "error", serr)
		}
	}
	return err
}
