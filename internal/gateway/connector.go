package gateway

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway/mask"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// Kind is a session kind: what the front asked the connector to serve.
type Kind = connector.Kind

// Session kinds.
const (
	KindTerminal = connector.KindTerminal
	KindExec     = connector.KindExec
	KindStream   = connector.KindStream
	KindDatagram = connector.KindDatagram
	KindHTTP     = connector.KindHTTP
)

// Datagrams are the datagrams of one session. flow numbers a client flow (its
// source address on the client): a DNS client sends each query from a new port,
// and the answers must go back to their flow.
type Datagrams interface {
	Recv(buf []byte) (flow uint32, n int, err error) // one datagram from the client
	Send(flow uint32, p []byte) error                // one datagram to the client
	Close() error
}

// Connector serves the sessions of one resource type. It does not log: Serve
// returns its errors and the pipeline writes them. Nothing runs before the first Serve.
type Connector interface {
	Type() string
	Kinds() []Kind
	Serve(ctx context.Context, s *Session) error // ctx is canceled on terminate and drain
}

// TargetDialer marks a connector that reaches its target through Session.Dial
// (every built-in one). Open checks the host it dials against Config.DenyLocalTargets
// before StartSession, so a refusal is a target_not_allowed denial, not a failed session.
type TargetDialer interface{ DialsTarget() }

// PreSession is an optional Connector interface: Open runs it on an accepted
// KindStream before StartSession, within PreSessionTimeout. peek returns the next
// n bytes of conn without consuming them (at most PreSessionBuffer); conn takes
// the protocol's answers. An error refuses the stream before any session exists;
// Handled closes it as served (ErrHandled). Serve later reads the stream from
// its first byte.
type PreSession interface {
	PreSession(ctx context.Context, r Resource, peek func(n int) ([]byte, error), conn io.ReadWriteCloser) (PreSessionResult, error)
}

// PreSessionResult is what a PreSession learned: Handled ends the stream without
// a session, DBName is the database StartSession records, State is what the
// connector keeps for its later calls on the session (Session.PreSession);
// the core only carries it.
type PreSessionResult struct {
	Handled bool
	DBName  string
	State   any
}

// GateNotifier is an optional Connector interface of a stream accepted
// before the start (PreSession) whose protocol can tell the client to
// wait for a session gate: GateWait shows msg (again on each call),
// GateRefuse refuses with msg. Neither consumes the client's bytes.
type GateNotifier interface {
	GateWait(ctx context.Context, s *Session, msg string) error
	GateRefuse(ctx context.Context, s *Session, msg string) error
}

// Prober is an optional Connector interface: the health prober calls Probe
// instead of its TCP connect, within the probe timeout. dial is the pipeline's
// guarded dialer; Probe sends no credentials.
type Prober interface {
	Probe(ctx context.Context, r Resource, dial func(ctx context.Context, network, address string) (net.Conn, error)) error
}

var (
	connMu   sync.RWMutex
	connRegs = map[string]Connector{}
)

// RegisterConnector adds c; it panics on a duplicate type or empty Kinds.
func RegisterConnector(c Connector) {
	if len(c.Kinds()) == 0 {
		panic(fmt.Sprintf("gateway: connector %q has no kinds", c.Type()))
	}
	connMu.Lock()
	defer connMu.Unlock()
	if _, dup := connRegs[c.Type()]; dup {
		panic(fmt.Sprintf("gateway: connector %q already registered", c.Type()))
	}
	connRegs[c.Type()] = c
}

// LookupConnector returns the connector of a resource type.
func LookupConnector(typ string) (Connector, bool) {
	connMu.RLock()
	defer connMu.RUnlock()
	c, ok := connRegs[typ]
	return c, ok
}

// RecheckCapability is reported with the connector types: this gateway decides
// a session again after the server recorded it (stillAllowed), so the server
// may let the start wait.
const RecheckCapability = "session-recheck"

// connectors lists the registered types, HostCertCapability, RelayCapability and
// RecheckCapability in ascending order, for Enroll and heartbeats.
func connectors() []string {
	connMu.RLock()
	defer connMu.RUnlock()
	out := make([]string, 0, len(connRegs)+3)
	for t := range connRegs {
		out = append(out, t)
	}
	out = append(out, HostCertCapability, RelayCapability, RecheckCapability)
	slices.Sort(out)
	return out
}

// Session is one opened session; the front fills Terminal, Exec, Stream or Datagram by Kind.
type Session struct {
	ID       uuid.UUID
	Kind     Kind
	Front    string // "ssh"
	User     User
	Resource Resource
	Secret   Secret
	ClientIP netip.Addr
	Terminal *Terminal                          // KindTerminal
	Exec     *Exec                              // KindExec
	Stream   io.ReadWriteCloser                 // KindStream; half-close through CloseWrite when the stream has it
	Gone     <-chan struct{}                    // closed once the client closed Stream, unread input or not; nil: the front does not tell
	Datagram Datagrams                          // KindDatagram
	Target   string                             // KindStream, KindDatagram: the requested host:port
	PinKey   func(alg string, key []byte) error // pins the target host key through the server unless the snapshot pins it; mismatch is ErrHostKeyMismatch
	// SignCert has the server sign publicKey, the ssh wire form of this
	// session's own key, for login and returns the certificate in wire form;
	// the private key never leaves the gateway.
	SignCert func(ctx context.Context, login string, publicKey []byte) ([]byte, error)
	// CheckHostCert checks the host key (wire form) a target offers at addr
	// against the current snapshot's host CAs; a refusal is ErrHostKeyMismatch.
	CheckHostCert func(addr string, key []byte) error
	// Command is what the connector runs (KindExec, KindTerminal with a command):
	// the command the PDP decided, or the request's when the type runs none.
	// The console sets it to the last line it ran.
	Command string
	// Classes and Paths are those of Command; the console sets the classes
	// and paths of every line it ran, sorted and unique.
	Classes, Paths []string
	// Console marks a shell served by ConsoleServer: CheckCommand checks a
	// line (command) run in cwd, with home resolving "~", telling the user
	// about an approval wait on notice; nil for any other session.
	Console      bool
	CheckCommand func(ctx context.Context, command, cwd, home string, notice io.Writer) (CommandCheck, error)
	// RemoteForward is the remote forward (ssh -R) of a KindStream session
	// from tcpip-forward; Stream is nil.
	RemoteForward *RemoteForward
	// Dial connects to the target; on the embedded gateway it refuses local
	// addresses with ErrTargetNotAllowed. Its connections close when the session ends.
	Dial      func(ctx context.Context, network, address string) (net.Conn, error)
	Recording RecordingSink     // a no-op sink for kinds the type does not record
	Metrics   *metrics.Registry // for connector counters; nil means a private registry
	Log       *slog.Logger      // of the gateway, for what is about more than this session; nil: none
	// HTTP is the http side of a KindHTTP session; nil for any other.
	HTTP *HTTPSession
	// Child opens a child of a KindHTTP or KindStream session (child.go);
	// nil for any other, a child too.
	Child ChildOpener
	// Restrictions are what a gated or filtered session may not do
	// (RestrictAll).
	Restrictions Restrictions
	// PodIdentity: the connector may use the identity of the pod the gateway
	// runs in. False on the server's embedded gateway, whose pod is the server's.
	PodIdentity bool
	// PreSession is the State of the stream's PreSession, for the
	// connector's GateWait, GateRefuse and Serve; nil without one.
	PreSession any
	// GateHeld: the connector's GateWait told the client to wait for a
	// gate; the connector sets it, Serve then skips what GateWait sent.
	GateHeld bool

	start     startArgs      // what StartSession recorded of its sign-in, for its children
	finished  atomic.Bool    // finish ran
	holder    uuid.UUID      // whose slot it holds (activeSessions.takeFor); uuid.Nil: not decided yet
	outcome   *execOutcome   // an exec's exit status and output hash, kept by Run
	fetches   sessionFetches // the credential references Open and the write credential resolved
	cut       bool           // the gateway ended it (sweeper, lock, cancel, drain), set by Run
	ref       string         // the reference Secret was resolved from; never sent to the client
	refetched atomic.Bool    // ref was read again after a login refusal (once per session)
	prior     Secret         // the credential a refetch or the first issuer replaced; still masked
	admin     *Secret        // the admin slot StartSession sent, until the issuers ran
	adminErr  error          // the admin slot's read at Open failed (resolveOpen); issue refuses with it
	issued    []issued       // releases of the credentials issuers gave it; finish calls them
	gates     []Gate         // the gates that apply to it; nil: none
	gate      *gateRun       // its gates once admitted; nil: none
	filter    *Filter        // its output filter; nil: no rule applies

	farewell atomic.Pointer[func(text string)] // how its connector says Farewell; nil: it cannot
}

// Redact removes the credential values from text bound for the log, the
// longest first. A header value shorter than mask.MinSecretLen stays, as in
// mask (it is rarely a secret and would hide ordinary text); every other
// credential is redacted at any length.
func (s Secret) Redact(text string) string { return redact(text, s.Kind, s.Values()) }

// redact removes values (longest first) of a credential of kind from text.
func redact(text, kind string, values [][]byte) string {
	for _, v := range values {
		if kind != "headers" || len(v) >= mask.MinSecretLen {
			text = strings.ReplaceAll(text, string(v), "[redacted]")
		}
	}
	return text
}

// headerKinds are the credentials an HTTP upstream gets in a header, or could
// send back in one: a value in a header loses the white space at its ends.
var headerKinds = []string{"headers", "basic", "cookie", "api_key", "bearer", "assertion"}

// Values are the values of the credential that must never be shown, longest
// first; one of headerKinds has each value with and without the white space at
// its ends.
func (s Secret) Values() [][]byte {
	out := s.values()
	if !slices.Contains(headerKinds, s.Kind) {
		return out
	}
	for _, v := range out {
		t := textproto.TrimBytes(v)
		if len(t) == len(v) || len(t) == 0 || s.Kind == "cookie" && len(t) < mask.MinSecretLen {
			continue
		}
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b []byte) int { return len(b) - len(a) })
	return out
}

// Window is a terminal size.
type Window struct{ Cols, Rows int }

// Terminal is an interactive session.
type Terminal struct {
	io.ReadWriter               // user input / output to the user
	Term          string        // terminal type from pty-req; "" means no PTY
	Command       string        // "" is a shell; otherwise a command with a PTY
	Window        Window        // initial size
	Resize        <-chan Window // later size changes
	SetExitStatus func(code int)
}

// Exec is a command without a PTY.
type Exec struct {
	Command        string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	SetExitStatus  func(code int)
}
