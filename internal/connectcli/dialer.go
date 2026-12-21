package connectcli

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Endpoint is where the gateway listens: its SSH address, its WebSocket URL and
// the URL of the server's relay to it. HTTPClient (see RelayClient) signs in to
// the relay; the other two do not use it.
type Endpoint struct {
	SSHAddress, WSURL, RelayURL string
	HTTPClient                  *http.Client
}

// Dialer opens the transport connection to the gateway.
type Dialer func(ctx context.Context, ep Endpoint) (net.Conn, error)

var _ Dialer = Dial

const wsPath = "/v1/ssh" // the gateway's WebSocket path, used when a URL has none

// Transport settings of Dial; tests replace them.
var (
	dialTimeout = 3 * time.Second           // for each way to the gateway
	proxyFunc   = http.ProxyFromEnvironment // HTTPS_PROXY, HTTP_PROXY, NO_PROXY
	wsTLS       *tls.Config                 // nil: the system roots
)

// way is one way to the gateway; label names it when several ways failed.
type way struct {
	label string
	dial  func(context.Context) (net.Conn, error)
}

// ways are the ways to ep in the order Dial tries them.
func (ep Endpoint) ways() []way {
	var ws []way
	if ep.SSHAddress != "" {
		d := net.Dialer{KeepAlive: 30 * time.Second}
		ws = append(ws, way{"ssh " + ep.SSHAddress + ": ", func(ctx context.Context) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", ep.SSHAddress)
		}})
	}
	if ep.WSURL != "" {
		ws = append(ws, way{"websocket " + ep.WSURL + ": ", func(ctx context.Context) (net.Conn, error) {
			return dialWS(ctx, ep.WSURL)
		}})
	}
	if ep.RelayURL != "" { // no label: its errors name the URL also alone
		ws = append(ws, way{"", func(ctx context.Context) (net.Conn, error) {
			return dialRelay(ctx, ep.RelayURL, ep.HTTPClient)
		}})
	}
	return ws
}

// Dial connects to the gateway the first way that works: over TCP to
// ep.SSHAddress, over WebSocket to ep.WSURL, through the server's relay at
// ep.RelayURL, each within dialTimeout. ctx bounds the dial only, not the
// connection; its end stops the search.
// ponytail: the way is chosen again on every dial; keep the choice for the
// process if 3 s per blocked way on each reconnect get noticeable.
func Dial(ctx context.Context, ep Endpoint) (net.Conn, error) {
	var first, all error
	for i, w := range ep.ways() {
		wctx, cancel := context.WithTimeout(ctx, dialTimeout)
		c, err := w.dial(wctx)
		cancel()
		if err == nil {
			return c, nil
		}
		if i == 0 {
			first, all = err, fmt.Errorf("gateway unreachable: %s%w", w.label, err)
		} else {
			first, all = nil, fmt.Errorf("%w; %s%w", all, w.label, err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	if all == nil {
		return nil, errors.New("gateway address is not set")
	}
	return nil, cmp.Or(first, all) // the error of the only way as it is
}

// dialWS opens a WebSocket to rawURL (an empty path is wsPath) through the
// proxy of proxyFunc.
func dialWS(ctx context.Context, rawURL string) (net.Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Path == "" {
		u.Path = wsPath
	}
	tr := &http.Transport{Proxy: proxyFunc, TLSClientConfig: wsTLS}
	defer tr.CloseIdleConnections()
	c, _, err := openWS(ctx, u, &http.Client{Transport: tr}) //nolint:bodyclose // websocket.Dial owns the body
	return c, err
}

// openWS opens a WebSocket to u with hc and returns it as a connection of
// binary messages, or the server's answer (nil without one) and an error.
func openWS(ctx context.Context, u *url.URL, hc *http.Client) (net.Conn, *http.Response, error) {
	c, res, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		return nil, res, err
	}
	nc := websocket.NetConn(context.WithoutCancel(ctx), c, websocket.MessageBinary)
	return wsConn{Conn: nc, remote: wsAddr(urlHostPort(u))}, res, nil
}

// wsConn is a WebSocket connection whose RemoteAddr is the URL's host:port:
// the library gives a dialed connection an address without a port, which
// known_hosts refuses.
type wsConn struct {
	net.Conn
	remote wsAddr
}

func (c wsConn) RemoteAddr() net.Addr { return c.remote }

type wsAddr string

func (wsAddr) Network() string  { return "websocket" }
func (a wsAddr) String() string { return string(a) }

// HostKeyAddr is the address the gateway host key is known under, whichever way
// the connection takes: ep.SSHAddress (port 2222 when it has none), else the
// host:port of ep.WSURL (443 for wss, 80 for ws), else the name of the pool
// behind ep.RelayURL; "" without an address.
func HostKeyAddr(ep Endpoint) string {
	switch {
	case ep.SSHAddress != "":
		return withPort(ep.SSHAddress, defaultGatewayPort)
	case ep.WSURL == "":
		return relayHostKeyAddr(ep.RelayURL)
	}
	u, err := url.Parse(ep.WSURL)
	if err != nil {
		return ""
	}
	return urlHostPort(u)
}

// urlHostPort is the host:port of a ws:// or wss:// URL.
func urlHostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "wss" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// withPort is hostport, or host with port when it has none.
func withPort(hostport, port string) string {
	if _, _, err := net.SplitHostPort(hostport); err == nil {
		return hostport
	}
	return net.JoinHostPort(strings.Trim(hostport, "[]"), port)
}
