package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// connIdle is how long a kept connection stays open without a call: less
	// than the idle limit of a gateway, and it holds no relay slot for nothing.
	connIdle = time.Minute
	// connDialLimit bounds a dial with its login, as the gateway does.
	connDialLimit = 30 * time.Second
	// keptOpenLimit is how long a kept connection may take to open a session;
	// one that takes longer is lost (the network changed, the machine slept).
	keptOpenLimit = 5 * time.Second
)

var errConnsClosed = errors.New("the agent run ended")

// connKey is what a connection was opened with; a call that needs another
// address, host key or certificate takes another connection.
type connKey struct{ sshAddress, wsURL, relayURL, hostKey, cert string }

// sshConns keeps one SSH connection per resource for the commands of a run.
// Calls at the same time share it, its dial too. It closes after idle without
// a call.
type sshConns struct {
	idle, openLimit time.Duration // connIdle and keptOpenLimit; tests shrink them

	mu      sync.Mutex
	current map[string]*sshConn   // by resource: the connection new calls take
	open    map[*sshConn]struct{} // also the retired ones that calls still use
	closed  bool
	closing sync.WaitGroup // clients that closeLocked closes
}

// sshConn is one connection. client and err are set before ready is closed;
// the fields below them are guarded by sshConns.mu.
type sshConn struct {
	resource string
	key      connKey
	cancel   context.CancelFunc // ends the dial
	ready    chan struct{}
	client   *ssh.Client
	err      error

	uses  int
	timer *time.Timer // idle: runs while uses is 0
}

func newSSHConns() *sshConns {
	return &sshConns{idle: connIdle, openLimit: keptOpenLimit, current: map[string]*sshConn{}, open: map[*sshConn]struct{}{}}
}

// acquire is the connection to resource opened with key, for one call until
// release or drop. Without one it is dialed; ctx ends the wait of this call,
// and the dial only when no other call waits for it. kept reports a connection
// that was open before the call.
func (p *sshConns) acquire(ctx context.Context, resource string, key connKey, dial func(context.Context) (*ssh.Client, error)) (c *sshConn, kept bool, err error) {
	if c, kept, err = p.take(ctx, resource, key, dial); err != nil {
		return nil, false, err
	}
	select {
	case <-c.ready:
		err = c.err
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		p.release(c)
		return nil, false, err
	}
	return c, kept, nil
}

// take adds a use to the current connection of resource when it has key, else
// retires it and starts to dial another.
func (p *sshConns) take(ctx context.Context, resource string, key connKey, dial func(context.Context) (*ssh.Client, error)) (c *sshConn, kept bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, false, errConnsClosed
	}
	if c = p.current[resource]; c != nil && c.key == key {
		c.uses++
		if c.timer != nil {
			c.timer.Stop()
		}
		return c, c.dialed(), nil
	}
	if c != nil {
		p.retireLocked(c)
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connDialLimit)
	c = &sshConn{resource: resource, key: key, cancel: cancel, ready: make(chan struct{}), uses: 1}
	p.current[resource], p.open[c] = c, struct{}{}
	go p.dial(dctx, c, dial)
	return c, false, nil
}

// dial opens c. A connection lost later is found by the next call.
func (p *sshConns) dial(ctx context.Context, c *sshConn, dial func(context.Context) (*ssh.Client, error)) {
	defer c.cancel()
	client, err := dial(ctx)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("no login to the gateway within %s", connDialLimit)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	c.client, c.err = client, err
	close(c.ready)
	if err != nil {
		p.retireLocked(c)
	} else if _, wanted := p.open[c]; !wanted { // every call left or the run ended meanwhile
		go func() { _ = client.Close() }()
	}
}

// dialed reports whether the dial of c has ended.
func (c *sshConn) dialed() bool {
	select {
	case <-c.ready:
		return true
	default:
		return false
	}
}

// release ends one use of c. Without another, a retired connection and one
// that is still dialing close; any other waits idle for the next call.
func (p *sshConns) release(c *sshConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c.uses--
	switch {
	case c.uses > 0:
	case p.current[c.resource] != c || !c.dialed():
		p.closeLocked(c)
	default:
		if c.timer == nil {
			c.timer = time.AfterFunc(p.idle, func() { p.expire(c) })
		} else {
			c.timer.Reset(p.idle)
		}
	}
}

// retire keeps new calls off c; it closes with the last call that uses it.
func (p *sshConns) retire(c *sshConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.retireLocked(c)
}

// drop is retire and release.
func (p *sshConns) drop(c *sshConn) {
	p.retire(c)
	p.release(c)
}

func (p *sshConns) retireLocked(c *sshConn) {
	if p.current[c.resource] == c {
		delete(p.current, c.resource)
	}
	if c.uses == 0 {
		p.closeLocked(c)
	}
}

// expire closes c unless a call took it as the timer fired.
func (p *sshConns) expire(c *sshConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c.uses == 0 {
		p.retireLocked(c)
	}
}

// closeLocked ends the dial of c or closes its connection, once; the close of a
// WebSocket waits for the other side, so only close waits for it.
func (p *sshConns) closeLocked(c *sshConn) {
	if _, ok := p.open[c]; !ok {
		return
	}
	delete(p.open, c)
	if p.current[c.resource] == c {
		delete(p.current, c.resource)
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	c.cancel()
	if c.dialed() && c.client != nil {
		p.closing.Go(func() { _ = c.client.Close() })
	}
}

// close closes every connection, those in use too, and waits for it; acquire
// fails from then on.
func (p *sshConns) close() {
	p.mu.Lock()
	p.closed = true
	for c := range p.open {
		p.closeLocked(c)
	}
	p.mu.Unlock()
	p.closing.Wait()
}
