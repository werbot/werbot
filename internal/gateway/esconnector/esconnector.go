// Package esconnector serves "elasticsearch" sessions: an http.Server on
// the session's stream checks every request with the query Guard and proxies
// the allowed ones to the database with the session's credential, streaming
// the replies back.
package esconnector

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/connector"
	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/httpstream"
	"github.com/werbot/werbot/internal/platform/logging"
	"github.com/werbot/werbot/internal/platform/sqlclass"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

func init() { gateway.RegisterConnector(Connector{}) }

// dialTimeout bounds a dial to the database and its TLS handshake.
const dialTimeout = 10 * time.Second

// Connector serves "elasticsearch" sessions.
type Connector struct{}

// Type is "elasticsearch".
func (Connector) Type() string { return connes.TypeName }

// Kinds is stream only.
func (Connector) Kinds() []gateway.Kind { return []gateway.Kind{gateway.KindStream} }

// DialsTarget marks the connector as dialing through Session.Dial.
func (Connector) DialsTarget() {}

// Serve answers the HTTP requests of the session's stream until the client
// closes it: each one is checked, then proxied to the database with the
// session's credential. A session that cannot start answers the first
// request with the gateway's 502, then ends. A cancel of ctx is not an
// error.
func (Connector) Serve(ctx context.Context, s *gateway.Session) error {
	if s.Stream == nil {
		return errors.New("elasticsearch: remote forwards are not supported")
	}
	defer s.Stream.Close()
	h := gateway.HooksFrom(ctx)
	c, err := newSession(s, h)
	if err != nil {
		_ = serve(ctx, s.Stream, unstarted(s.Resource.Name), errorLog(s))
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer c.up.close()
	c.g = dbproxy.NewGuard(s, h, dbproxy.GuardConfig{Type: connes.TypeName, Dialect: dbproxy.SQLDialect(connes.Dialect),
		Options: sqlclass.Options{SecretTables: c.cfg.GetSecretTables()}, Metrics: s.Metrics})
	defer c.g.Close()
	err = serve(ctx, s.Stream, c, c.errLog)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// unstarted answers the first request of a session that could not start
// with the gateway's 502 naming the resource, as Redis and MongoDB answer
// theirs, and closes the connection.
func unstarted(resource string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close")
		unreachable(w, resource)
	})
}

// errorLog is the log of the HTTP server and the proxy of s, to slog without its credential.
func errorLog(s *gateway.Session) *log.Logger {
	return logging.HTTP(slog.Default(), func(text string) string { return s.Secret.Redact(text) })
}

// Bounds of the HTTP server of one session.
const (
	readHeaderTimeout = 30 * time.Second
	maxHeaderBytes    = 1 << 20
)

// serve runs an HTTP/1 server of h on stream until the client closes it
// or ctx ends, then waits for the request in flight.
func serve(ctx context.Context, stream io.ReadWriteCloser, h http.Handler, errLog *log.Logger) error {
	return httpstream.Serve(ctx, stream, &http.Server{Handler: h, ReadHeaderTimeout: readHeaderTimeout,
		MaxHeaderBytes: maxHeaderBytes, ErrorLog: errLog})
}

// session is one served stream.
type session struct {
	s      *gateway.Session
	cfg    *elasticsearchv1.Config
	h      gateway.SessionHooks
	g      *dbproxy.Guard
	up     *upstream // the one connection to the database
	target *url.URL  // scheme and host:port of the database
	auth   string    // the session's Authorization; "" sends none
	t0     time.Time
	errLog *log.Logger // of the HTTP server and the proxy, to slog
	rp     *httputil.ReverseProxy
	cur    *exchange // the request the server serves; one at a time
}

func newSession(s *gateway.Session, h gateway.SessionHooks) (*session, error) {
	cfg, err := resourceConfig(s.Resource)
	if err != nil {
		return nil, err
	}
	c := &session{s: s, cfg: cfg, h: h, t0: time.Now(), errLog: errorLog(s)}
	if c.auth, err = c.login(s.Secret); err != nil {
		return nil, err
	}
	u, _ := connes.ParseURL(cfg.GetUrl()) // Validate parsed it
	ep := connes.Endpoint(cfg)
	c.target = &url.URL{Scheme: u.Scheme, Host: net.JoinHostPort(ep.Host, strconv.Itoa(int(ep.Ports[0].Port)))}
	var tc *tls.Config
	if u.Scheme == "https" {
		if tc, err = sdkgw.ClientTLS("verify-full", cfg.GetCaPem(), ep.Host, nil); err != nil {
			return nil, err
		}
	}
	c.up = &upstream{dial: func(ctx context.Context) (net.Conn, error) { return dialDB(ctx, s.Dial, c.target.Host, tc) }}
	c.rp = c.newProxy()
	return c, nil
}

// dialDB dials the database at addr through dial, with TLS of tc unless
// nil, within dialTimeout.
func dialDB(ctx context.Context, dial func(ctx context.Context, network, address string) (net.Conn, error), addr string, tc *tls.Config) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	nc, err := dial(ctx, "tcp", addr)
	if err != nil || tc == nil {
		return nc, err
	}
	conn := tls.Client(nc, tc)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = nc.Close()
		return nil, err
	}
	return conn, nil
}

// resourceConfig is the validated config of an elasticsearch resource.
func resourceConfig(r gateway.Resource) (*elasticsearchv1.Config, error) {
	var cfg elasticsearchv1.Config
	if err := protojson.Unmarshal(r.Config, &cfg); err != nil {
		return nil, fmt.Errorf("elasticsearch: resource config: %w", err)
	}
	if err := connes.Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var (
	errNoAgentUsername = errors.New("elasticsearch: agent_username is not set")
	errNoUsername      = errors.New("elasticsearch: username is required for password credentials")
)

// login is the session's Authorization of sec: a person's as the
// resource's username, an agent's (limits set) password as its
// agent_username (Ruling G20); an API key names its own user.
func (c *session) login(sec gateway.Secret) (string, error) {
	user := c.cfg.GetUsername()
	if c.h.Limits != nil && connector.CredentialKind(sec.Kind) == connector.CredentialPassword {
		if user = c.cfg.GetAgentUsername(); user == "" {
			return "", errNoAgentUsername
		}
	}
	return authHeader(user, sec)
}

// RoundTrip sends req to the database (the proxy's transport). A 401 to
// the session's own Authorization reads the credential again, once per
// session (gateway.LoginWithRefetch), and sends the same request once more
// with the new value, which later requests keep; otherwise the 401 goes to
// the client as the database sent it.
func (c *session) RoundTrip(req *http.Request) (*http.Response, error) {
	if c.auth == "" || req.Header.Get("Authorization") != c.auth {
		return c.up.RoundTrip(req)
	}
	var res *http.Response
	err := gateway.LoginWithRefetch(req.Context(), c.s, func(sec gateway.Secret) error {
		out, err := c.retry(req, res, sec)
		if err != nil {
			res = nil // closed
			return err
		}
		if res, err = c.up.RoundTrip(out); err == nil && res.StatusCode == http.StatusUnauthorized { //nolint:bodyclose // the proxy or the retry closes it
			return gateway.ErrTargetAuth
		}
		return err
	})
	if errors.Is(err, gateway.ErrTargetAuth) && res != nil {
		return res, nil
	}
	return res, err
}

// retry is req to send: as it is the first time (refused is nil), else a
// copy with its body and the Authorization of the refetched sec, which
// becomes the session's; the refused reply is closed.
func (c *session) retry(req *http.Request, refused *http.Response, sec gateway.Secret) (*http.Request, error) {
	if refused == nil {
		return req, nil
	}
	_ = refused.Body.Close()
	auth, err := c.login(sec)
	if err != nil {
		return nil, err
	}
	c.auth = auth
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", auth)
	if req.GetBody != nil {
		out.Body, _ = req.GetBody()
	}
	return out, nil
}

// authHeader is the Authorization of a credential: Basic of user and a
// password, ApiKey of an API key, none for an empty secret (the database
// decides).
func authHeader(user string, sec gateway.Secret) (string, error) {
	if len(sec.Value) == 0 {
		return "", nil
	}
	switch connector.CredentialKind(sec.Kind) {
	case connector.CredentialPassword:
		if user == "" {
			return "", errNoUsername
		}
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+string(sec.Value))), nil
	case connector.CredentialAPIKey:
		return "ApiKey " + string(sec.Value), nil
	}
	return "", fmt.Errorf("elasticsearch: unsupported credential kind %q", sec.Kind)
}
