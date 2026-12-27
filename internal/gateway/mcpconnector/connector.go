// Package mcpconnector serves "mcp" sessions: an HTTP/1.1 server on the
// session's stream reads each MCP Streamable HTTP request of the client
// strictly and proxies it to the resource's upstream server with the
// session's credential, streaming the answers back.
package mcpconnector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	connmcp "github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/httpstream"
	"github.com/werbot/werbot/internal/platform/logging"
)

// Bounds of an mcp session.
const (
	MaxRequestBody  = 4 << 20      // a client request body; more is 413
	MaxListBody     = 4 << 20      // a tools/list answer the gateway reads
	AgentReadMax    = 8 << 20      // a tools/call answer read for an agent
	AgentResultMax  = 64 << 10     // a tools/call result sent to an agent
	MaxLoggedArgs   = 4 << 10      // the arguments of a querylog line
	HeaderCheckFrom = "2026-07-28" // the protocol version that must send Mcp-Method and Mcp-Name
)

func init() { gateway.RegisterConnector(New()) }

// Connector serves "mcp" sessions.
type Connector struct{}

// New is the mcp connector.
func New() *Connector { return &Connector{} }

// Type is "mcp".
func (*Connector) Type() string { return connmcp.TypeName }

// Kinds is stream only.
func (*Connector) Kinds() []gateway.Kind { return []gateway.Kind{gateway.KindStream} }

// DialsTarget marks the connector as dialing through Session.Dial.
func (*Connector) DialsTarget() {}

// Serve answers the HTTP requests of the session's stream until the client
// closes it or ctx ends (both nil). Its Guard decides each tools/call
// (mcp.call) and writes the querylog.
func (*Connector) Serve(ctx context.Context, s *gateway.Session) error {
	if s.Stream == nil {
		return errors.New("mcp: remote forwards are not supported")
	}
	defer s.Stream.Close()
	c, err := newSession(s, gateway.HooksFrom(ctx))
	if err != nil {
		return err
	}
	defer c.client.CloseIdleConnections()
	c.g = dbproxy.NewGuard(s, c.h, dbproxy.GuardConfig{Type: connmcp.TypeName, Action: callAction, Metrics: s.Metrics})
	defer c.g.Close()
	return httpstream.Serve(ctx, s.Stream, &http.Server{Handler: c, ReadHeaderTimeout: readHeaderTimeout,
		MaxHeaderBytes: maxHeaderBytes, ErrorLog: logging.HTTP(slog.Default(), func(text string) string { return c.prev.Redact(c.secret.Redact(text)) })})
}

// Bounds of the HTTP server of one session.
const (
	readHeaderTimeout = 10 * time.Second
	maxHeaderBytes    = 64 << 10
)

// session is one served stream. Its HTTP server serves one request at a
// time, so the handlers share the catalog and the Guard without locks.
type session struct {
	h      gateway.SessionHooks
	cfg    *mcpv1.Config
	url    string
	client *http.Client
	secret gateway.Secret // the current credential; refreshed on a 401
	prev   gateway.Secret // the credential the last refresh replaced; still masked (Ruling G4)
	cred   http.Header    // the headers that carry secret
	agent  bool           // an agent run's session: agent.go restricts it
	g      *dbproxy.Guard
	tools  map[string]tool // the catalog: the tools of the upstream's lists by name
	lists  int             // the gateway's own tools/list requests
	t0     time.Time
}

func newSession(s *gateway.Session, h gateway.SessionHooks) (*session, error) {
	cfg, err := resourceConfig(s.Resource)
	if err != nil {
		return nil, err
	}
	client, err := newClient(s.Dial, cfg)
	if err != nil {
		return nil, err
	}
	c := &session{h: h, cfg: cfg, url: cfg.GetUrl(), client: client, tools: map[string]tool{}, t0: time.Now(),
		agent: s.User.Agent != nil}
	if err := c.setSecret(s.Secret); err != nil {
		return nil, err
	}
	return c, nil
}

// resourceConfig is the validated config of an mcp resource.
func resourceConfig(r gateway.Resource) (*mcpv1.Config, error) {
	var cfg mcpv1.Config
	if err := protojson.Unmarshal(r.Config, &cfg); err != nil {
		return nil, fmt.Errorf("mcp: resource config: %w", err)
	}
	if err := connmcp.Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ServeHTTP serves one client request: only /mcp, only from a loopback
// Origin (or none); GET (never an agent's) and DELETE go to the upstream as
// they are, a POST after its checks.
func (c *session) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path != "/mcp":
		http.NotFound(w, r)
	case !loopbackOrigin(r.Header):
		http.Error(w, "origin not allowed", http.StatusForbidden)
	case r.Method == http.MethodGet && c.agent:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	case r.Method == http.MethodGet || r.Method == http.MethodDelete:
		_, _ = c.forward(w, r, nil, nil)
	case r.Method == http.MethodPost:
		c.post(w, r)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// post checks a POST (Content-Type 415, size 413, the message and its
// headers 400) and forwards it; the upstream never gets a refused one.
func (c *session) post(w http.ResponseWriter, r *http.Request) {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBody+1))
	if err != nil {
		return
	}
	if len(body) > MaxRequestBody {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	m, err := ParseMessage(body)
	if rerr, ok := errors.AsType[*RPCError](err); ok {
		writeRPCError(w, http.StatusBadRequest, nil, rerr)
		return
	}
	if rerr := checkHeaders(r.Header, m); rerr != nil {
		writeRPCError(w, http.StatusBadRequest, m.ID, rerr)
		return
	}
	if body, ok := c.admit(w, body, &m); ok {
		c.dispatch(w, r, body, &m)
	}
}

// dispatch serves a checked message: a tools/call through the Guard, a
// tools/list filtered by the catalog (once the session checks operations),
// anything else forwarded. Every request, not a notification or a
// response, gets a querylog line.
func (c *session) dispatch(w http.ResponseWriter, r *http.Request, body []byte, m *Message) {
	switch {
	case m.Method == "" || m.Notification:
		_, _ = c.forward(w, r, body, m)
	case m.Method == "tools/call":
		c.call(w, r, body, m)
	case m.Method == "tools/list" && c.checked():
		c.logRequest(m.Method)
		c.list(w, r, body, m)
	default:
		c.logRequest(m.Method)
		_, _ = c.forward(w, r, body, m)
	}
}

// checked reports whether the session checks its operations: zero hooks
// (no PDP) check none, as the Guard does.
func (c *session) checked() bool { return c.h.PDP != nil }

// loopbackOrigin reports whether the request has no Origin or one whose
// host is 127.0.0.1, localhost or [::1].
func loopbackOrigin(h http.Header) bool {
	v, ok := h["Origin"]
	if !ok {
		return true
	}
	if len(v) != 1 {
		return false
	}
	u, err := url.Parse(v[0])
	if err != nil {
		return false
	}
	switch u.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

// writeRPCError answers status with err for the request id (null when none).
func writeRPCError(w http.ResponseWriter, status int, id json.RawMessage, err *RPCError) {
	writeJSON(w, status, rpcError(id, err))
}

// rpcError is the JSON-RPC error response err to id (null when none).
func rpcError(id json.RawMessage, err *RPCError) any {
	type rpcErr struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	return struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcErr          `json:"error"`
	}{"2.0", idOrNull(id), rpcErr{err.Code, err.Message}}
}

// writeToolError answers a tools/call with a tool result that is an error,
// with meta as its _meta when not nil.
func writeToolError(w http.ResponseWriter, id json.RawMessage, text string, meta map[string]string) {
	writeJSON(w, http.StatusOK, toolError(id, text, meta))
}

// toolError is the response to the tools/call id with a tool result that
// is the error text, with meta as its _meta when not nil.
func toolError(id json.RawMessage, text string, meta map[string]string) any {
	type content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type result struct {
		Content []content         `json:"content"`
		IsError bool              `json:"isError"`
		Meta    map[string]string `json:"_meta,omitempty"`
	}
	return struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  result          `json:"result"`
	}{"2.0", idOrNull(id), result{[]content{{"text", text}}, true, meta}}
}

func idOrNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
