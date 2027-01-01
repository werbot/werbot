package connectcli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

// certLife is longer than a run of werbot connect is meant to last.
const certLife = 30 * 24 * time.Hour

// localCert is the TLS identity of a local port, a new key and a self-signed
// certificate for the loopback names kept in memory only, for HTTP/1.1 (kubectl
// upgrades need no other), and the PEM a client trusts it by.
func localCert() (*tls.Config, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "werbot connect"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(certLife),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}, DNSNames: []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	conf := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	return conf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// localConnKey holds the *localConn of a request.
type localConnKey struct{}

// localConn is a connection to the port of a cluster with a way to the gateway
// of its own: one channel, one gateway session, closed with the connection.
type localConn struct {
	net.Conn
	up       *http.Transport
	admitted bool // a request of it showed the token; its requests come one at a time
}

func (c *localConn) Close() error {
	c.up.CloseIdleConnections()
	return c.Conn.Close()
}

// clusterListener gives every accepted connection its localConn.
type clusterListener struct {
	net.Listener
	wrap func(net.Conn) *localConn
}

func (l clusterListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return l.wrap(c), nil
}

// serveCluster serves the TLS port of a cluster until ctx ends: every request
// shows the token of the run, which stops here, and goes to the gateway over
// the channel of its connection, upgrades and watches included.
func (b *binding) serveCluster(ctx context.Context) {
	var requests sync.RWMutex // held for reading by every request in flight
	quiet := log.New(io.Discard, "", 0)
	srv := &http.Server{
		Handler:           b.clusterHandler(&requests, quiet),
		ReadHeaderTimeout: headerTimeout, MaxHeaderBytes: maxHeader, ErrorLog: quiet,
		DisableGeneralOptionsHandler: true, // OPTIONS * shows the token too
		BaseContext:                  func(net.Listener) context.Context { return ctx },
		ConnContext: func(cctx context.Context, c net.Conn) context.Context {
			return context.WithValue(cctx, localConnKey{}, c.(*tls.Conn).NetConn())
		},
	}
	ln := clusterListener{Listener: b.ln, wrap: func(c net.Conn) *localConn {
		from := c.RemoteAddr()
		return &localConn{Conn: c, up: &http.Transport{DisableCompression: true,
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) { return b.dialCluster(dctx, ctx, from) }}}
	}}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(tls.NewListener(ln, b.kube.tls)) // ends with the listener: Once or the end
	}()
	<-ctx.Done()
	_ = srv.Close()
	<-served
	requests.Lock() // every request has ended
	defer requests.Unlock()
}

// clusterHandler checks the token of every request and passes the request on.
func (b *binding) clusterHandler(requests *sync.RWMutex, quiet *log.Logger) http.Handler {
	port := b.ln.(*guard) // listen made it
	check := &guard{spec: ListenSpec{Token: b.token}, hosts: port.hosts}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.RLock()
		defer requests.RUnlock()
		c := r.Context().Value(localConnKey{}).(*localConn)
		reason := check.refusal(r)
		if reason == "" && b.once && !c.admitted && !port.claim() {
			reason = "port already used"
		}
		if reason != "" {
			port.reject(reason)
			w.Header().Set("Connection", "close")
			writeStatus(w, http.StatusForbidden, "Forbidden", strings.TrimSpace(refusalText))
			return
		}
		c.admitted = true
		// an upgraded connection outlives the server's Close: the end closes it
		defer context.AfterFunc(r.Context(), func() { _ = c.Close() })()
		(&httputil.ReverseProxy{Transport: c.up, Rewrite: toGateway, FlushInterval: -1,
			ErrorHandler: gatewayFailed, ErrorLog: quiet}).ServeHTTP(w, r)
	})
}

// toGateway sends a request on without the token of the port: the gateway knows
// who asks from the SSH session. httputil.ReverseProxy also drops the hop-by-hop
// headers, Forwarded and X-Forwarded-*, and query parameters it cannot parse.
func toGateway(pr *httputil.ProxyRequest) {
	pr.Out.URL.Scheme, pr.Out.URL.Host = "http", "werbot-gateway" // names no host: the dialer opens a channel
	pr.Out.Host = pr.In.Host
	pr.Out.Body = httpserver.WholeBody(pr.Out)
	pr.Out.Header.Del("Authorization")
	pr.Out.Header.Del(SessionHeader)
}

// gatewayText is why the gateway did not open a channel, in words for the user.
type gatewayText string

func (t gatewayText) Error() string { return string(t) }

func gatewayFailed(w http.ResponseWriter, _ *http.Request, err error) {
	msg := "werbot: the gateway connection failed"
	if t, ok := errors.AsType[gatewayText](err); ok {
		msg = string(t)
	}
	writeStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable", msg)
}

// writeStatus answers as a Kubernetes API server does, so that kubectl shows message.
func writeStatus(w http.ResponseWriter, code int, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "apiVersion": "v1", "metadata": struct{}{},
		"status": "Failure", "message": message, "reason": reason, "code": code})
}

// channelConn is a direct-tcpip channel as a connection of the transport.
type channelConn struct {
	ssh.Channel
	from net.Addr
	stop func() bool
}

func (c *channelConn) Close() error {
	c.stop()
	return c.Channel.Close()
}

func (c *channelConn) LocalAddr() net.Addr { return c.from }

func (c *channelConn) RemoteAddr() net.Addr { return c.from }

// A channel has no deadlines; its connection is closed to end a wait.
func (c *channelConn) SetDeadline(time.Time) error      { return nil }
func (c *channelConn) SetReadDeadline(time.Time) error  { return nil }
func (c *channelConn) SetWriteDeadline(time.Time) error { return nil }

// dialCluster opens the channel of the local connection from; the end of ctx closes it.
func (b *binding) dialCluster(dctx, ctx context.Context, from net.Addr) (net.Conn, error) {
	ch, reqs, err := b.openChannel(dctx, "direct-tcpip", from)
	if err != nil {
		text := b.openText(err)
		if ctx.Err() == nil && dctx.Err() == nil {
			_, _ = io.WriteString(b.stderr, text+"\n")
		}
		return nil, gatewayText(text)
	}
	go ssh.DiscardRequests(reqs)
	go func() { _, _ = io.Copy(b.stderr, ch.Stderr()) }()
	return &channelConn{Channel: ch, from: from, stop: context.AfterFunc(ctx, func() { _ = ch.Close() })}, nil
}
