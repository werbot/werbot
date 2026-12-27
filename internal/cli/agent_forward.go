package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

const (
	// maxForwards bounds the open connections through one run. Whoever holds
	// one without a login loses it when the gateway's login limit ends.
	maxForwards = 64
	// repeatAfter is how long a repeated error of the forwarder stays unprinted.
	repeatAfter = time.Minute
)

var errForwardsFull = fmt.Errorf("too many open connections through this agent run (at most %d)", maxForwards)

// forwarder gives the child of an agent run a loopback port for each pool
// behind a relay: only the parent has the run token the relay asks for.
type forwarder struct {
	cancel context.CancelFunc
	dial   connectcli.Dialer
	ports  map[connectcli.Endpoint]int
	slots  chan struct{}
	wg     sync.WaitGroup

	mu      sync.Mutex // guards the rest
	stderr  io.Writer
	printed map[string]time.Time // when each text was printed last
}

// startForwarder listens on 127.0.0.1 for every distinct endpoint of eps with a
// relay URL and forwards each connection over dial, until ctx ends or Close.
// Every local user can connect to such a port during the run. That leads to the
// gateway's SSH login and no further: the run key is in a 0600 file.
func startForwarder(ctx context.Context, eps []connectcli.Endpoint, dial connectcli.Dialer, stderr io.Writer) (*forwarder, error) {
	ctx, cancel := context.WithCancel(ctx)
	f := &forwarder{cancel: cancel, dial: dial, ports: map[connectcli.Endpoint]int{}, slots: make(chan struct{}, maxForwards), stderr: stderr, printed: map[string]time.Time{}}
	for _, ep := range eps {
		if _, ok := f.port(ep); ok || ep.RelayURL == "" {
			continue
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			f.Close()
			return nil, err
		}
		f.ports[ep] = ln.Addr().(*net.TCPAddr).Port
		f.wg.Go(func() { f.accept(ctx, ln, ep) })
	}
	return f, nil
}

// port is the loopback port that leads to ep, if it has one.
func (f *forwarder) port(ep connectcli.Endpoint) (int, bool) {
	p, ok := f.ports[ep]
	return p, ok
}

// Close closes the ports and their connections and waits until they are gone.
func (f *forwarder) Close() {
	f.cancel()
	f.wg.Wait()
}

// accept forwards the connections of ln to ep until ctx ends.
func (f *forwarder) accept(ctx context.Context, ln net.Listener, ep connectcli.Endpoint) {
	defer context.AfterFunc(ctx, func() { _ = ln.Close() })()
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // EMFILE and the like
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		select {
		case f.slots <- struct{}{}:
			f.wg.Go(func() {
				defer func() { <-f.slots }()
				f.forward(ctx, c, ep)
			})
		default:
			_ = c.Close()
			f.report(errForwardsFull)
		}
	}
}

// forward dials ep once and relays local and the new connection until one of
// them or ctx ends. A gateway connection that takes no more input ends with its
// output: the client gets that whole, and what it still sends is dropped.
func (f *forwarder) forward(ctx context.Context, local net.Conn, ep connectcli.Endpoint) {
	defer local.Close() //nolint:errcheck // closed either way
	gw, err := f.dial(ctx, ep)
	if err != nil {
		if ctx.Err() == nil {
			f.report(err)
		}
		return
	}
	var up sync.WaitGroup
	defer up.Wait()
	defer gw.Close() //nolint:errcheck // closed either way
	defer context.AfterFunc(ctx, func() { _ = local.Close(); _ = gw.Close() })()

	var left atomic.Bool // the client went first
	up.Go(func() {
		src := &source{Reader: local}
		_, _ = io.Copy(gw, src)
		if src.err == nil { // the write ended it
			_, _ = io.Copy(io.Discard, local)
			return
		}
		left.Store(true)
		_ = gw.Close()
	})
	src := &source{Reader: gw}
	_, _ = io.Copy(local, src)
	if src.err != nil && src.err != io.EOF && !left.Load() && ctx.Err() == nil { //nolint:errorlint // a wrapped EOF is a broken connection
		f.report(src.err)
	}
	_ = local.Close()
}

// source keeps the error that ended its reads, io.EOF included: io.Copy does
// not tell a failed read from a failed write.
type source struct {
	io.Reader
	err error
}

func (s *source) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	s.err = err
	return n, err
}

// localAddr is the local address in the text of a network error.
var localAddr = regexp.MustCompile(`\S+->`)

// report prints err, the same text at most once per repeatAfter: a child that
// tries again and again does not fill the terminal. Local addresses are left
// out, their port differs on every connection.
func (f *forwarder) report(err error) {
	text := localAddr.ReplaceAllString(err.Error(), "")
	f.mu.Lock()
	defer f.mu.Unlock()
	if at, ok := f.printed[text]; ok && time.Since(at) < repeatAfter {
		return
	}
	f.printed[text] = time.Now()
	_, _ = fmt.Fprintf(f.stderr, "werbot: %s\n", text)
}

// runRelayClient signs in to the relays of the server of run. A server that
// refuses the run itself ends the search and the redials of connect: another
// try has the same token.
func runRelayClient(run *clientauth.AgentProfile) *http.Client {
	hc := run.HTTPClient()
	hc.Transport = runRefusals{hc.Transport}
	return connectcli.RelayClient(run.Server, hc)
}

type runRefusals struct{ next http.RoundTripper }

func (t runRefusals) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	why := runRefusal(res)
	if why == "" {
		return res, nil
	}
	_ = res.Body.Close()
	return nil, fmt.Errorf("%w: the server refused the agent run: %s (%d)", connectcli.ErrSignerFinal, why, res.StatusCode)
}

// runRefusals403 are the starts of the server's texts for a run that may not act
// (agentic.CheckRun) and what the user reads instead.
var runRefusals403 = [][2]string{
	{"agent run is not active", "it has ended or is paused"},
	{"agent run not found", "it does not exist"},
	{"agent is frozen", "the agent is frozen"},
	{"agent is locked", "the agent or the run is locked"},
}

// runRefusal is why the server refused the run, "" for any other answer, which
// the caller reads.
func runRefusal(res *http.Response) string {
	switch res.StatusCode {
	case http.StatusUnauthorized:
		return "its token expired or was revoked"
	case http.StatusForbidden:
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<10))
		for _, r := range runRefusals403 {
			if strings.HasPrefix(string(b), r[0]) {
				return r[1]
			}
		}
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(b), res.Body), res.Body}
	}
	return ""
}
