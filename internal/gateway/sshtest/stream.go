package sshtest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"sync"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

// ServeStream runs an SSH server on conn that takes any password, and hands each
// channel to program. The server closes a channel only when program does, and
// its window is that of OpenSSH, 2 MiB. It returns once conn has ended. conn may
// be a net.Pipe, as in a test in fake time.
func ServeStream(t testing.TB, conn net.Conn, program func(gossh.Channel)) {
	conn = newQueued(conn)
	defer func() { _ = conn.Close() }()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Errorf("sshtest: host key: %v", err)
		return
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Errorf("sshtest: host signer: %v", err)
		return
	}
	cfg := &gossh.ServerConfig{PasswordCallback: func(gossh.ConnMetadata, []byte) (*gossh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	_, chans, reqs, err := gossh.NewServerConn(conn, cfg)
	if err != nil {
		return // the client has left
	}
	go gossh.DiscardRequests(reqs)
	for nc := range chans {
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go gossh.DiscardRequests(reqs)
		go program(ch)
	}
}

// queued is a connection whose writes do not wait for the other side: both sides
// of an SSH handshake write first.
type queued struct {
	net.Conn
	out   chan []byte
	done  chan struct{}
	close func()
}

func newQueued(conn net.Conn) *queued {
	q := &queued{Conn: conn, out: make(chan []byte, 1024), done: make(chan struct{})}
	q.close = sync.OnceFunc(func() { close(q.done) })
	go func() {
		for {
			select {
			case p := <-q.out:
				_, _ = conn.Write(p)
			case <-q.done:
				return
			}
		}
	}()
	return q
}

func (q *queued) Write(p []byte) (int, error) {
	select {
	case q.out <- bytes.Clone(p):
		return len(p), nil
	case <-q.done:
		return 0, net.ErrClosed
	}
}

func (q *queued) Close() error { q.close(); return q.Conn.Close() }
