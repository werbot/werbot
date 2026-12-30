package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// realConnectors are those that this package imports, by type.
var realConnectors = gateway.TakeConnectors()

// endCase is one kind of session of a connector.
type endCase struct {
	typ  string
	kind gateway.Kind
	name string // "" is the kind
	// target starts the target of the case; addr is empty for one without TCP.
	target func(t *testing.T) endTarget
}

type endTarget struct {
	addr string // of the TCP target: the gateway gets the address of a tap
	// session sets the resource at host:port and the rest of s.
	session func(s *gateway.Session, host string, port uint32)
	greet   func(t *testing.T, f *front) // what comes before the request, as a login; may be nil
	request []byte                       // the target answers it
}

// config is the resource config v as the server sends it.
func config(v map[string]any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

const endWithin = time.Second

// limitReasons are the ends of a session whose user still has the access.
var limitReasons = []string{"idle_timeout", "max_duration"}

// heldAnswer bounds what an http session may still give its client after one of
// limitReasons, within answerGrace: the rest of an answer that the gateway got before the end. That is the
// window of an HTTP/2 stream of net/http, 4 MiB, and the buffers of the proxy. The target
// is cut at the end as everywhere.
const heldAnswer = 4<<20 + 128<<10

// TestTargetConnectionEndsPerConnector: the connection to the target has the life of the
// session, for every connector and kind.
func TestTargetConnectionEndsPerConnector(t *testing.T) {
	for _, c := range endCases() {
		name := c.typ + "/" + string(c.kind)
		if c.name != "" {
			name = c.typ + "/" + c.name
		}
		t.Run(name, func(t *testing.T) { targetEnds(t, c, "terminated") })
		if c.kind == gateway.KindHTTP {
			for _, reason := range limitReasons {
				t.Run(name+"/"+reason, func(t *testing.T) { targetEnds(t, c, reason) })
			}
		}
	}
}

func targetEnds(t *testing.T, c endCase, reason string) {
	conn := realConnectors[c.typ]
	require.NotNil(t, conn)
	target := c.target(t)
	var tap *connectortest.Tap
	var host string
	var port uint32
	if target.addr != "" {
		tap = connectortest.NewTap(t, target.addr)
		host, port = splitAddr(t, tap.Addr)
	}
	dials := &dialLog{}
	g := gateway.NewEndGateway(t, false, dials.dial)
	f := newFront(t)
	done := g.Run(t.Context(), t, conn, func(s *gateway.Session) {
		f.as(s, c.kind)
		target.session(s, host, port)
	})
	if target.greet != nil {
		target.greet(t, f)
	}
	var before int64
	if tap != nil {
		before = tap.State().Down
	}
	f.stick()
	send(t, f, target.request)
	require.Eventually(t, f.holds, 5*time.Second, time.Millisecond, "the answer is on its way to the client")
	if tap != nil {
		require.Greater(t, tap.State().Down, before, "the answer is the target's")
	}
	open := func() int {
		if tap != nil {
			return tap.State().Open
		}
		return dials.open()
	}
	require.Positive(t, open(), "positive control")

	g.End(reason)
	require.Eventually(t, func() bool { return open() == 0 }, endWithin, time.Millisecond, "the connection to the target is open")
	require.Zero(t, dials.open(), "every connection that the session dialed")
	f.markEnd()
	dialed := dials.count()
	var accepted int
	if tap != nil {
		accepted = tap.State().Accepted
	}
	go func() { _, _ = f.user.Write(target.request) }() // fails, or nobody takes it
	f.release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	require.Eventually(t, func() bool { return slices.Equal(g.Ended(), []string{reason}) }, 5*time.Second, time.Millisecond)
	if slices.Contains(limitReasons, reason) {
		assert.LessOrEqual(t, len(bytes.Join(f.output(), nil)), heldAnswer, "output after the end that the gateway did not hold")
	} else {
		assert.Empty(t, f.output(), "output after the end")
	}
	assert.Equal(t, dialed, dials.count(), "a new connection after the end")
	if tap != nil {
		assert.Equal(t, accepted, tap.State().Accepted, "a new connection after the end")
	}
}

// send writes the input p of the client.
func send(t *testing.T, f *front, p []byte) {
	t.Helper()
	require.NoError(t, f.user.SetWriteDeadline(time.Now().Add(5*time.Second)))
	_, err := f.user.Write(p)
	require.NoError(t, err)
	require.NoError(t, f.user.SetWriteDeadline(time.Time{}))
}

func splitAddr(t *testing.T, addr string) (string, uint32) {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	n, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	return host, uint32(n)
}

// dialLog dials and keeps the connections.
type dialLog struct {
	mu    sync.Mutex
	conns []net.Conn
}

func (d *dialLog) dial(ctx context.Context, network, address string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err == nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.conns = append(d.conns, c)
	}
	return c, err
}

func (d *dialLog) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.conns)
}

// open counts the connections that are not closed.
func (d *dialLog) open() (n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.conns {
		if !errors.Is(c.SetDeadline(time.Time{}), net.ErrClosed) {
			n++
		}
	}
	return n
}

// TestEveryConnectorHasAnEndCase: a connector of the server or one of its kinds without a
// case in endCases fails here.
func TestEveryConnectorHasAnEndCase(t *testing.T) {
	const module = "github.com/werbot/werbot/internal/gateway/"
	file, err := parser.ParseFile(token.NewFileSet(), "../app/connectors.go", nil, parser.ImportsOnly)
	require.NoError(t, err)
	var registered, tested []string
	for _, i := range file.Imports {
		if name, ok := strings.CutPrefix(strings.Trim(i.Path.Value, `"`), module); ok && !strings.HasPrefix(name, "secrets/") {
			registered = append(registered, name)
		}
	}
	require.NotEmpty(t, registered)
	kinds := map[string][]gateway.Kind{}
	for _, c := range endCases() {
		conn := realConnectors[c.typ]
		require.NotNil(t, conn, "connector %s: import it in this package", c.typ)
		typ := reflect.Indirect(reflect.ValueOf(conn)).Type()
		if name := strings.TrimPrefix(typ.PkgPath(), module); !slices.Contains(tested, name) {
			tested = append(tested, name)
		}
		kinds[c.typ] = append(kinds[c.typ], c.kind)
	}
	assert.ElementsMatch(t, registered, tested, "each connector of the server needs a case in endCases")
	for typ, c := range realConnectors {
		for _, k := range c.Kinds() {
			assert.Contains(t, kinds[typ], k, "connector %s: kind %s needs a case in endCases", typ, k)
		}
	}
}
