//go:build unix

package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/sshdgram"
)

// init ends this binary when ssh runs it as "<exe> proxy <arg>": it would run
// every test again, and those start the next ssh.
func init() {
	if len(os.Args) > 1 && os.Args[1] == "proxy" {
		os.Exit(1)
	}
}

// relayedPool is a pool behind a relay on its own test server: the relay
// bridges to an SSH gateway that takes the run certificates of h.
type relayedPool struct {
	url, gateway string // the relay URL and the gateway's own SSH address
	hostKey      string
	port         uint16                 // the one port of its resources
	refuse       atomic.Pointer[string] // the relay answers 403 with this text
	open         atomic.Int32           // relayed connections

	mu    sync.Mutex
	auth  []string // Authorization headers of the relay
	conns []net.Conn
}

func startRelayedPool(t *testing.T, h *harness) *relayedPool {
	t.Helper()
	host := newSigner(t)
	p := &relayedPool{hostKey: string(ssh.MarshalAuthorizedKey(host.PublicKey()))}
	conf := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if c, ok := k.(*ssh.Certificate); ok && bytes.Equal(c.SignatureKey.Marshal(), h.ca.PublicKey().Marshal()) {
			return nil, nil
		}
		return nil, io.ErrUnexpectedEOF
	}}
	conf.AddHostKey(host)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	p.gateway = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns = append(p.conns, c)
			p.mu.Unlock()
			go p.serveSSH(c, conf)
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ssh/{pool_id}", p.relay)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p.url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/ssh/" + uuid.NewString()
	return p
}

func (p *relayedPool) relay(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.auth = append(p.auth, r.Header.Get("Authorization"))
	p.mu.Unlock()
	if text := p.refuse.Load(); text != nil {
		http.Error(w, *text, http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	p.open.Add(1)
	defer p.open.Add(-1)
	nc := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	defer nc.Close() //nolint:errcheck // test relay
	gw, err := net.Dial("tcp", p.gateway)
	if err != nil {
		return
	}
	go func() { _, _ = io.Copy(gw, nc); _ = gw.Close() }()
	_, _ = io.Copy(nc, gw)
}

// serveSSH answers every exec with "relayed" and the resource request with
// the port of p.
func (p *relayedPool) serveSSH(c net.Conn, conf *ssh.ServerConfig) {
	defer c.Close() //nolint:errcheck // test gateway
	_, chans, reqs, err := ssh.NewServerConn(c, conf)
	if err != nil {
		return
	}
	go func() {
		for r := range reqs {
			info, _ := json.Marshal(sshdgram.ResourceInfo{Kinds: []string{"stream"}, Ports: []sshdgram.Port{{Port: p.port}}})
			_ = r.Reply(r.Type == sshdgram.ResourceRequest, info)
		}
	}()
	for nc := range chans {
		ch, chReqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range chReqs {
				_ = r.Reply(r.Type == "exec", nil)
				if r.Type == "exec" {
					_, _ = io.WriteString(ch, "relayed\n")
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{}))
					_ = ch.Close()
				}
			}
		}()
	}
}

// refuseWith makes the relay answer 403 and ends the open connections.
func (p *relayedPool) refuseWith(text string) {
	p.refuse.Store(&text)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
}

// seen are the Authorization headers of the relay.
func (p *relayedPool) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string{}, p.auth...)
}

// resource is a resource of typ behind the relay only.
func (p *relayedPool) resource(name, typ string) *werbotv1.AccessibleResource {
	return &werbotv1.AccessibleResource{Name: name, Type: typ, Kinds: []string{"stream"}, Allowed: true, RelayUrl: p.url, HostKey: p.hostKey}
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	s, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	return s
}
