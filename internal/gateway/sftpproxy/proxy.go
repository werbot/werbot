package sftpproxy

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// Guard judges and logs the checked operations of one session.
type Guard interface {
	// Check decides op. Allow false refuses it with SSH_FX_PERMISSION_DENIED
	// and Message; an error (the context ended) ends the proxy.
	Check(ctx context.Context, op Op) (dbproxy.Verdict, error)
	// Log writes one querylog line.
	Log(e dbproxy.Entry)
	// Version is the version of the current snapshot (recheck).
	Version() string
}

// STATUS codes of draft-ietf-secsh-filexfer-02.
const (
	fxOK               = 0
	fxEOF              = 1
	fxNoSuchFile       = 2
	fxPermissionDenied = 3
	fxFailure          = 4
)

// Errors that end the session: the login's home cannot be resolved, or
// fails shellclass.SafeHome (Ruling G7).
var (
	ErrNoHome     = errors.New("sftp: cannot resolve home directory")
	ErrUnsafeHome = errors.New("sftp: unsupported home directory")
)

// errClosed ends a wait of the client reader once the session is closed.
var errClosed = errors.New("sftp: session closed")

// proxy is the state of one session. The client reader checks requests one
// at a time and is the only writer to the target; the target reader
// answers the client. mu guards the fields below it.
type proxy struct {
	client, target io.ReadWriteCloser
	g              Guard
	start          time.Time
	home           string
	cancel         context.CancelFunc

	wmu sync.Mutex // writes to the client

	mu        sync.Mutex
	lastID    uint32
	pending   map[uint32]*call   // requests sent to the target, by the id sent
	inflight  int                // client requests the target has not answered yet
	answering bool               // an answer, off inflight already, is being written to the client
	opening   int                // checked OPEN and OPENDIR awaiting their reply
	handles   map[string]*handle // open handles, by the target's handle string
	clientEOF bool

	own                 chan reply    // the reply to the one own request in flight
	room                chan struct{} // an answer took inflight below MaxInFlight
	closed, drained     chan struct{}
	closeOnce, drainOne sync.Once
}

// call is a request sent to the target. An own request (REALPATH, LSTAT
// for path resolution) is answered to the gateway only.
type call struct {
	own      bool
	clientID uint32
	typ      byte
	handle   string // READ, WRITE, CLOSE
	offset   uint64 // READ, WRITE
	length   int64  // WRITE data
	at       time.Time
	op       *checked // nil when not checked
}

// checked is an allowed op, its verdict and the snapshot version read
// before its decision; fresh marks an OPEN that truncates or creates
// exclusively, shared one that writes a file another handle has open.
type checked struct {
	op            Op
	v             dbproxy.Verdict
	version       string
	fresh, shared bool
}

// reply is the target's answer to an own request.
type reply struct {
	typ byte
	r   response
}

// Proxy relays SFTP version 3 between client and target until either side
// ends, ctx ends or a packet breaks the protocol or a limit. Before reading
// client requests it resolves the login's home (REALPATH "."). Each checked
// request is decided by g on the paths the target resolves; a refused one
// never reaches the target. Opens are logged at CLOSE with their bytes and,
// for a complete transfer, sha256. After the handshake the end of either
// stream returns nil; after the client's, the replies still due are
// delivered first. When ctx ends, Proxy returns ctx.Err().
func Proxy(ctx context.Context, client, target io.ReadWriteCloser, g Guard) error {
	inner, cancel := context.WithCancel(ctx)
	defer cancel()
	p := &proxy{
		client: client, target: target, g: g, start: time.Now(), cancel: cancel,
		pending: map[uint32]*call{}, handles: map[string]*handle{},
		own: make(chan reply, 1), room: make(chan struct{}, 1), closed: make(chan struct{}), drained: make(chan struct{}),
	}
	stop := context.AfterFunc(ctx, p.close)
	defer stop()
	defer p.logUnclosed() // also when a panic passes
	defer p.close()
	err := p.run(inner)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// run relays the handshake, then both directions until the first ends.
func (p *proxy) run(ctx context.Context) error {
	if err := p.handshake(); err != nil {
		return err
	}
	ends := make(chan error, 2)
	g := gateway.NewGuard(p.close, gateway.Secret{})
	g.Go(func() error { defer p.close(); ends <- p.fromTarget(); return nil })
	g.Go(func() error { defer p.close(); ends <- p.fromClient(ctx); return nil })
	_ = g.Wait() // only a panic, for the pipeline
	return <-ends
}

// close ends both streams and every wait; it is safe to repeat.
func (p *proxy) close() {
	p.closeOnce.Do(func() {
		p.mu.Lock() // orders the close of target after the last write of a reader in awaitRoom
		close(p.closed)
		p.mu.Unlock()
		p.cancel()
		_ = p.client.Close()
		_ = p.target.Close()
	})
}

// handshake relays the client's INIT and the target's VERSION, which must
// be version 3.
func (p *proxy) handshake() error {
	pk, frame, err := readPacket(p.client, nil)
	if err != nil {
		return err
	}
	if pk.typ != typeInit {
		return ErrMalformed
	}
	if _, err := p.target.Write(frame); err != nil {
		return err
	}
	if pk, frame, err = readPacket(p.target, frame); err != nil {
		return err
	}
	if err := checkVersion(pk); err != nil {
		return err
	}
	_, err = p.client.Write(frame)
	return err
}

// findHome resolves the login's home at the target; it must pass
// shellclass.SafeHome (Ruling G7).
func (p *proxy) findHome() error {
	home, code, err := p.realpath(".")
	switch {
	case err != nil:
		return err
	case code != fxOK:
		return ErrNoHome
	case !shellclass.SafeHome(home):
		return ErrUnsafeHome
	}
	p.home = home
	return nil
}

// fromClient checks and forwards client requests in order.
func (p *proxy) fromClient(ctx context.Context) error {
	if err := p.findHome(); err != nil {
		return err
	}
	var buf []byte
	for p.awaitRoom() { // before the read: a request is decided when it can go
		pk, frame, err := readPacket(p.client, buf)
		buf = frame
		switch {
		case err == io.EOF: //nolint:errorlint // readPacket returns io.EOF itself
			return p.drain()
		case err != nil:
			return err
		}
		r, err := parseRequest(pk)
		if err != nil {
			return err
		}
		if err := p.request(ctx, pk.id, frame, r); err != nil {
			return err
		}
	}
	return errClosed
}

// request forwards r, a client request with id id in frame, after its
// checks (handles, op); a refused one is answered by the gateway.
func (p *proxy) request(ctx context.Context, id uint32, frame []byte, r request) error {
	c := &call{clientID: id, typ: r.typ, at: time.Now()}
	name, classes, specs, isChecked := describe(r)
	err := p.recheck(ctx, r)
	if err == nil && isChecked {
		err = p.check(ctx, c, r, Op{Name: name, Classes: classes, Home: p.home}, specs)
	}
	var rf *refusal
	if errors.As(err, &rf) {
		p.wmu.Lock()
		defer p.wmu.Unlock()
		return writePacket(p.client, statusPacket(id, rf.code, rf.msg))
	}
	if err != nil {
		return err
	}
	if !isChecked {
		p.track(c, r)
	}
	return p.forward(c, frame)
}

// check resolves the paths of op at the target and asks the guard; an
// allowed op is set on c. An op the gateway refuses itself (Rulings G5, G6,
// limits) is never decided; it and a denial are logged as deny (Ruling
// T5-a), except a missing parent, which no rule refused.
func (p *proxy) check(ctx context.Context, c *call, r request, op Op, specs []pathSpec) error {
	err := p.paths(r, specs, &op) // sets op's paths only on success
	var rf *refusal
	if errors.As(err, &rf) && rf != errNoParent {
		logged := op // a client path failing pathOK is not logged
		if rf != errUnsafePath {
			logged.Paths, logged.raw = rawRefs(specs), true
		}
		p.g.Log(p.denied(&checked{op: logged}, c.at, rf.msg))
	}
	if err != nil {
		return err
	}
	version := p.g.Version() // before the decision: a newer one rechecks a handle
	v, err := p.g.Check(ctx, op)
	if err != nil {
		return err
	}
	ck := &checked{op: op, v: v, version: version, fresh: r.typ == typeOpen && fresh(r.pflags)}
	if !v.Allow {
		p.g.Log(p.denied(ck, c.at, v.Message))
		return &refusal{fxPermissionDenied, v.Message}
	}
	c.op = ck
	p.touch(ck)
	return nil
}

// paths checks the client's paths (Ruling G5) and the handle limit, then
// resolves specs at the target into op.
func (p *proxy) paths(r request, specs []pathSpec, op *Op) error {
	if slices.ContainsFunc(r.paths, func(s string) bool { return !pathOK(s) }) {
		return errUnsafePath
	}
	if (r.typ == typeOpen || r.typ == typeOpendir) && p.handlesFull() {
		return errHandles
	}
	return p.resolve(specs, op)
}

// forward sends a client request to the target under a new id.
func (p *proxy) forward(c *call, frame []byte) error {
	p.mu.Lock()
	id := p.newID()
	p.pending[id] = c
	p.inflight++
	if c.op != nil && (c.typ == typeOpen || c.typ == typeOpendir) {
		p.opening++
	}
	p.mu.Unlock()
	setID(frame, id)
	_, err := p.target.Write(frame)
	return err
}
