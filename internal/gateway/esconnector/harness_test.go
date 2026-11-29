package esconnector

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// marker is the session password of the fake database; tests check it never leaks.
const marker = "werbot-es-secret-marker-5c1e"

func passwordSecret(v string) gateway.Secret {
	return gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(v)}
}

func tcpDial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// gwOpts configure one served session.
type gwOpts struct {
	cfg    func(*elasticsearchv1.Config) // edits the resource config (url of the fake, username "app")
	secret *gateway.Secret               // nil: password marker
	hooks  gateway.SessionHooks
	dial   func(ctx context.Context, network, address string) (net.Conn, error) // nil: tcp
}

// gw is one session Connector serves over a pipe; hc reaches it over that
// one connection only.
type gw struct {
	rec  *connectortest.MemRecording
	hc   *http.Client
	cli  net.Conn
	done chan error
	once sync.Once
	err  error
	stop context.CancelFunc
}

func resourceOf(t testing.TB, url string, edit func(*elasticsearchv1.Config)) gateway.Resource {
	t.Helper()
	cfg := &elasticsearchv1.Config{Url: url, Username: "app"}
	if edit != nil {
		edit(cfg)
	}
	raw, err := protojson.Marshal(cfg)
	require.NoError(t, err)
	return gateway.Resource{ID: uuid.New(), Name: "es-test", Type: "elasticsearch", Config: raw}
}

func serveGW(t *testing.T, es *fakeES, o gwOpts) *gw {
	t.Helper()
	srvEnd, cliEnd := net.Pipe()
	g := &gw{rec: &connectortest.MemRecording{}, cli: cliEnd, done: make(chan error, 1)}
	s := &gateway.Session{Resource: resourceOf(t, es.URL, o.cfg), Secret: passwordSecret(marker), Dial: tcpDial,
		Stream: srvEnd, Recording: g.rec}
	if o.secret != nil {
		s.Secret = *o.secret
	}
	if o.dial != nil {
		s.Dial = o.dial
	}
	ctx, cancel := context.WithCancel(gateway.WithHooks(t.Context(), o.hooks))
	g.stop = cancel
	go func() { g.done <- Connector{}.Serve(ctx, s) }()
	var dialed bool
	g.hc = &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if dialed {
				return nil, errors.New("one connection per session")
			}
			dialed = true
			return cliEnd, nil
		},
		MaxConnsPerHost: 1, DisableCompression: true,
	}}
	t.Cleanup(func() { cancel(); _ = cliEnd.Close(); _ = g.wait() })
	return g
}

// wait is the result of Serve once it returned.
func (g *gw) wait() error {
	g.once.Do(func() { g.err = <-g.done })
	return g.err
}

// ended is the result of Serve, which must end within 5 seconds.
func (g *gw) ended(t *testing.T) error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- g.wait() }()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
		return nil
	}
}

// reply is a response as the client read it.
type reply struct {
	Status int
	Header http.Header
	Body   string
}

// do sends one request with header pairs (name, value, …) and reads the reply.
func (g *gw) do(t *testing.T, method, path, body string, header ...string) reply {
	t.Helper()
	res, err := g.send(t, method, path, body, header...)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return reply{Status: res.StatusCode, Header: res.Header, Body: string(b)}
}

func (g *gw) send(t *testing.T, method, path, body string, header ...string) (*http.Response, error) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, "http://127.0.0.1:9200"+path, rd)
	require.NoError(t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(header); i += 2 {
		if header[i] == "Host" {
			req.Host = header[i+1]
			continue
		}
		req.Header.Set(header[i], header[i+1])
	}
	return g.hc.Do(req)
}

// raw writes the request text req on the client's connection itself (hc
// unused) and reads the reply.
func (g *gw) raw(t *testing.T, req string) reply {
	t.Helper()
	_, err := io.WriteString(g.cli, req)
	require.NoError(t, err)
	res, err := http.ReadResponse(bufio.NewReader(g.cli), nil)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return reply{Status: res.StatusCode, Header: res.Header, Body: string(b)}
}

// entries are the querylog lines of the ended session.
func (g *gw) entries(t *testing.T) []dbproxy.Entry {
	t.Helper()
	g.hc.CloseIdleConnections()
	_ = g.cli.Close()
	_ = g.ended(t)
	return g.rec.Entries()
}

// listenGW serves Connector sessions of a resource of url (edited by edit)
// with secret and hooks on a loopback listener, one session per
// connection, as the pipeline does; it returns the listener's address.
func listenGW(tb testing.TB, url string, edit func(*elasticsearchv1.Config), secret gateway.Secret, hooks gateway.SessionHooks) string {
	tb.Helper()
	res := resourceOf(tb, url, edit)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(tb, err)
	ctx, cancel := context.WithCancel(gateway.WithHooks(context.Background(), hooks))
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				// the client stream as the pipeline hands it (countStream): no ReadFrom, WriteTo or deadlines
				s := &gateway.Session{Resource: res, Secret: secret, Dial: tcpDial, Stream: struct{ io.ReadWriteCloser }{nc},
					Recording: gateway.NopRecording(uuid.Nil, 0, 0, "")}
				_ = Connector{}.Serve(ctx, s)
			})
		}
	})
	tb.Cleanup(func() { cancel(); _ = ln.Close(); wg.Wait() })
	return ln.Addr().String()
}

// gatewayAnswer asserts a reply is the gateway's own: status, the JSON reason, the marks.
func gatewayAnswer(t *testing.T, r reply, status int, reason string) {
	t.Helper()
	require.Equal(t, status, r.Status, r.Body)
	require.Equal(t, string(denyJSON(status, reason)), r.Body)
	require.Equal(t, "application/json", r.Header.Get("Content-Type"))
	require.Equal(t, "Elasticsearch", r.Header.Get("X-Elastic-Product"))
	require.Equal(t, "1", r.Header.Get("X-Werbot-Response"))
}
