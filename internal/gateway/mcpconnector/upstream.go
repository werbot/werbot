package mcpconnector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/gateway"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// Headers of a client request the upstream gets; Mcp-Param-* go too.
var requestHeaders = []string{"Accept", "Content-Type", "Mcp-Protocol-Version", "Mcp-Session-Id", "Mcp-Method", "Mcp-Name", "Last-Event-Id"}

// Headers of an upstream response the client gets.
var responseHeaders = []string{"Content-Type", "Mcp-Session-Id", "Retry-After"}

const paramHeaderPrefix = "Mcp-Param-"

var (
	errOtherHost   = errors.New("redirect to another host is not allowed")
	errRejected    = errors.New("werbot: upstream rejected credentials")
	errUnavailable = &RPCError{jsonrpc.CodeInternalError, "werbot: upstream unavailable"}
)

// dialFunc connects to the upstream; Session.Dial in a session, the
// prober's guarded dialer in Probe.
type dialFunc = func(ctx context.Context, network, address string) (net.Conn, error)

// newClient is an HTTP client to the url of cfg that dials only through
// dial, trusts ca_pem (system roots when empty) and refuses a redirect to
// another scheme or host.
func newClient(dial dialFunc, cfg *mcpv1.Config) (*http.Client, error) {
	u, err := url.Parse(cfg.GetUrl())
	if err != nil {
		return nil, err
	}
	tc, err := sdkgw.ClientTLS("verify-full", cfg.GetCaPem(), u.Hostname(), nil)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{DialContext: dial, ForceAttemptHTTP2: true, TLSClientConfig: tc}
	return &http.Client{Transport: tr, CheckRedirect: sameHost}, nil
}

// sameHost allows a redirect only to the scheme and host of the request,
// at most 10 times.
func sameHost(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
		return errOtherHost
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

// credentialHeaders are the headers that carry sec to the upstream: each
// pair of a headers credential, Authorization of a bearer token,
// X-Werbot-Assertion of an assertion, none without a credential. The error
// never contains the value.
func credentialHeaders(sec gateway.Secret) (http.Header, error) {
	h := http.Header{}
	switch sec.Kind {
	case "":
	case "headers":
		var pairs map[string]string
		if err := json.Unmarshal(sec.Value, &pairs); err != nil {
			return nil, errors.New("mcp: invalid headers credential")
		}
		for k, v := range pairs {
			h.Set(k, v)
		}
	case "bearer":
		h.Set("Authorization", "Bearer "+string(sec.Value))
	case "assertion":
		h.Set("X-Werbot-Assertion", string(sec.Value))
	default:
		return nil, fmt.Errorf("mcp: unsupported credential kind %q", sec.Kind)
	}
	return h, nil
}

// unavailable is a transport error: the cause without the request URL.
func unavailable(err error) error {
	return errors.New("werbot: upstream unavailable: " + withoutURL(err).Error())
}

// withoutURL is the cause of a *url.Error, whose text has the URL, and any
// other err as it is: a path or a query can hold a token.
func withoutURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

// forward sends the client request r (body is the message m of a POST, nil
// otherwise) to the upstream and streams the answer back; n is the size of
// the body the client got from the upstream, err the failed exchange. A
// failed exchange answers a tools/call with a tool error and anything else
// with 502; a 401 after a refreshed credential answers a tools/call with
// "werbot: upstream rejected credentials".
func (c *session) forward(w http.ResponseWriter, r *http.Request, body []byte, m *Message) (n int64, err error) {
	call := m != nil && m.Method == "tools/call" && !m.Notification
	res, err := c.send(r, body)
	if err != nil {
		var id json.RawMessage
		if m != nil {
			id = m.ID
		}
		if call {
			writeToolError(w, id, err.Error(), nil)
			return 0, err
		}
		writeRPCError(w, http.StatusBadGateway, id, errUnavailable)
		return 0, err
	}
	defer res.Body.Close()
	if call && res.StatusCode == http.StatusUnauthorized && c.refreshable() {
		writeToolError(w, m.ID, errRejected.Error(), nil)
		return 0, errRejected
	}
	return c.relay(w, r, res, m)
}

// send sends r once; a 401 to a bearer token or an assertion refreshes the
// credential and sends r once more.
func (c *session) send(r *http.Request, body []byte) (*http.Response, error) {
	res, err := c.do(r, body)
	if err != nil || res.StatusCode != http.StatusUnauthorized || !c.refreshable() {
		return res, err
	}
	_ = res.Body.Close()
	sec, err := c.h.RefreshCredential(r.Context())
	if err != nil {
		return nil, err
	}
	if err := c.setSecret(sec); err != nil {
		return nil, err
	}
	return c.do(r, body)
}

// refreshable reports whether the credential can be refreshed on a 401.
func (c *session) refreshable() bool {
	return (c.secret.Kind == "bearer" || c.secret.Kind == "assertion") && c.h.RefreshCredential != nil
}

// setSecret makes sec the session's credential; the one it replaces stays
// masked until the next refresh (Ruling G4).
func (c *session) setSecret(sec gateway.Secret) error {
	h, err := credentialHeaders(sec)
	if err != nil {
		return err
	}
	c.prev, c.secret, c.cred = c.secret, sec, h
	return nil
}

// do sends r to the upstream with the allowed client headers and the
// session's credential.
func (c *session) do(r *http.Request, body []byte) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, c.url, rd)
	if err != nil {
		return nil, unavailable(err)
	}
	for _, k := range requestHeaders {
		if v, ok := r.Header[k]; ok {
			req.Header[k] = v
		}
	}
	for k, v := range r.Header {
		if strings.HasPrefix(k, paramHeaderPrefix) {
			req.Header[k] = v
		}
	}
	for k, v := range c.cred {
		req.Header[k] = v
	}
	res, err := c.client.Do(req) //nolint:gosec // G704: the resource's url, dialed only through Session.Dial; the client picks only GET, POST or DELETE
	if err != nil {
		return nil, unavailable(err)
	}
	return res, nil
}

// copyResponse sends res to the client: its status, the allowed headers and
// its body as it arrives, flushed after every read so each server-sent event
// reaches the client at once. It returns the size of the body sent.
func copyResponse(w http.ResponseWriter, res *http.Response) int64 {
	writeHeader(w, res)
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	var sent int64
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return sent
			}
			sent += int64(n)
			_ = rc.Flush()
		}
		if err != nil {
			return sent
		}
	}
}

// writeHeader sends the status and the allowed headers of res.
func writeHeader(w http.ResponseWriter, res *http.Response) {
	for _, k := range responseHeaders {
		if v, ok := res.Header[k]; ok {
			w.Header()[k] = v
		}
	}
	w.WriteHeader(res.StatusCode)
}
