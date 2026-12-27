package kubeproxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/werbot/werbot/internal/gateway"
)

// upgradeWait bounds the way to a started command: the connection, the answer of
// the API server and the streams.
var upgradeWait = 30 * time.Second

var errNoIdentity = errors.New("kubernetes: an exec without the identity of a user")

// ExecCall is the exec or attach the API server is asked for. Nothing else of the
// client's request goes there, no header above all.
type ExecCall struct {
	Path  string // canonical
	Query url.Values
	As    Identity
	For   *gateway.Resource // for the log of the gateway
	// Dial is that of the session the command runs in: once its access is taken, no more
	// input goes out. nil: that of the cluster.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// forUpgrades is c with a transport of its own that speaks HTTP/1.1 only, which
// alone can switch protocols, and keeps no connection. That of an answer that did
// switch is its body, an io.ReadWriteCloser.
func (c *Cluster) forUpgrades() *Cluster {
	tr := c.tr.Clone()
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	tr.DisableKeepAlives, tr.MaxResponseHeaderBytes = true, maxStatus
	return &Cluster{host: c.host, token: c.token, tr: tr}
}

// Exec runs call with the streams of s, which must be those its query names, until
// the command ends or ctx does: nil for code 0, an *ExitError for another one, a
// *StatusError in the words of the cluster, ErrTruncated for a stream that broke.
// Any other error may name addresses and is for no client.
//
// The way to the API server is always SPDY/3.1 over POST, whatever the client
// speaks: it needs the right to create on every version. A read of s.Stdin that
// waits when Exec returns goes on until Stdin ends.
func (c *Cluster) Exec(ctx context.Context, call ExecCall, s Streams) error {
	conn, err := c.upgrade(ctx, call)
	if err != nil {
		return err
	}
	e := &execConn{conn: conn}
	defer e.end()
	if err := e.open(ctx, s); err != nil {
		return err
	}
	return e.run(ctx, s)
}

// upgrade sends call and returns the connection once the API server switched it to
// SPDY/3.1 with version 4 of the protocol.
func (c *Cluster) upgrade(ctx context.Context, call ExecCall) (*peerConn, error) {
	ctx, cancel := context.WithTimeout(ctx, upgradeWait)
	defer cancel()
	req, err := c.execRequest(ctx, call)
	if err != nil {
		return nil, err
	}
	up := c.forUpgrades()
	if call.Dial != nil {
		up.tr.DialContext = call.Dial
	}
	res, err := up.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	conn, ok := res.Body.(io.ReadWriteCloser) // of a 101 only
	switch {
	case !ok:
		defer res.Body.Close() //nolint:errcheck // it is read
		return nil, refusedUpgrade(res)
	case !strings.EqualFold(res.Header.Get("Upgrade"), spdy.HeaderSpdy31) || res.Header.Get(httpstream.HeaderProtocolVersion) != protocolV4:
		_ = conn.Close()
		return nil, errors.New("kubernetes: the API server chose another stream protocol")
	}
	pc := newPeerConn(switched{conn}, conn)
	pc.held.belongs(call.For)
	return pc, nil
}

// execRequest is the request of call. It never leaves without a user to act as: the
// gateway itself would run the command.
func (c *Cluster) execRequest(ctx context.Context, call ExecCall) (*http.Request, error) {
	if call.As.User == "" {
		return nil, errNoIdentity
	}
	u := *c.host
	u.Path, u.RawPath, u.RawQuery = strings.TrimSuffix(u.Path, "/")+call.Path, "", call.Query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header = call.As.headers()
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", spdy.HeaderSpdy31)
	req.Header.Set(httpstream.HeaderProtocolVersion, protocolV4)
	return req, nil
}
