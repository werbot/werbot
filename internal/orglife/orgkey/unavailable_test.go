package orgkey_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
)

func TestUnavailable(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"no error":           {nil, false},
		"no key":             {orgkey.ErrNoKey, false},
		"another error":      {errors.New("cipher: message authentication failed"), false},
		"server error":       {&pgconn.PgError{Code: "57014"}, true},
		"wait ran out":       {context.DeadlineExceeded, true},
		"caller left":        {context.Canceled, true},
		"network":            {&net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, true},
		"not connected":      {&pgconn.ConnectError{Config: &pgconn.Config{}}, true},
		"end of the stream":  {io.EOF, true},
		"cut in a message":   {io.ErrUnexpectedEOF, true},
		"closed by the pool": {pgconn.ErrConnClosed, true},
	} {
		err := c.err
		if err != nil {
			err = fmt.Errorf("orgkey: read: %w", err)
		}
		assert.Equal(t, c.want, orgkey.Unavailable(err), name)
	}
}

// TestUnavailableOfKeys: the same for the errors Keys really returns.
func TestUnavailableOfKeys(t *testing.T) {
	r := newRig(t)
	v := seal(t, r.replica(t, r.box), r.a, "pw")
	seal(t, r.replica(t, r.box), r.b, "gives B a key")
	open := func(k *orgkey.Keys, v sealed) error {
		t.Helper()
		_, err := k.Open(t.Context(), r.a, v.ct, v.keyID)
		require.Error(t, err)
		return err
	}
	opens(t, r.replica(t, r.box), r.a, v, "pw")

	t.Run("wrong key or value", func(t *testing.T) {
		assert.False(t, orgkey.Unavailable(open(r.replica(t, r.box), sealed{v.ct, "org:00000000"})), "key id")
		assert.False(t, orgkey.Unavailable(open(r.replica(t, r.box), sealed{v.ct[:20], v.keyID})), "value")
		assert.False(t, orgkey.Unavailable(open(r.replica(t, newBox(t, 9)), v)), "installation key")
		_, err := r.replica(t, r.box).Open(t.Context(), r.b, v.ct, v.keyID)
		assert.False(t, orgkey.Unavailable(err), "another organization")
	})
	t.Run("locked", func(t *testing.T) {
		release := r.lockKeys(t)
		defer release()
		assert.True(t, orgkey.Unavailable(open(r.replica(t, r.box), v)))
	})
	t.Run("connection", func(t *testing.T) {
		p := newProxy(t, r.pool.Config())
		opens(t, p.keys(t, r), r.a, v, "pw")
		k := p.keys(t, r)
		require.NoError(t, k.Pool().Ping(t.Context()))
		release := r.lockKeys(t)
		defer release()
		failed := make(chan error, 1)
		go func() { _, err := k.Open(context.WithoutCancel(t.Context()), r.a, v.ct, v.keyID); failed <- err }()
		r.waiting(t)
		p.cut()
		err := <-failed
		require.Error(t, err)
		assert.True(t, orgkey.Unavailable(err), "lost: %v", err)
		err = open(p.keys(t, r), v)
		assert.True(t, orgkey.Unavailable(err), "refused: %v", err)
	})
}

// proxy stands between Keys and the database until cut.
type proxy struct {
	ln    net.Listener
	cfg   *pgxpool.Config // of a pool through the proxy
	mu    sync.Mutex
	conns []net.Conn
}

func newProxy(t *testing.T, cfg *pgxpool.Config) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	target := net.JoinHostPort(cfg.ConnConfig.Host, fmt.Sprint(cfg.ConnConfig.Port))
	p := &proxy{ln: ln, cfg: cfg}
	addr := ln.Addr().(*net.TCPAddr)
	cfg.ConnConfig.Host, cfg.ConnConfig.Port, cfg.ConnConfig.Fallbacks = "127.0.0.1", addr.AddrPort().Port(), nil
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				_ = in.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, in, out)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(in, out) }()
			go func() { _, _ = io.Copy(out, in) }()
		}
	}()
	t.Cleanup(p.cut)
	return p
}

func (p *proxy) keys(t *testing.T, r *rig) *orgkey.Keys {
	t.Helper()
	pool, err := pgxpool.NewWithConfig(t.Context(), p.cfg.Copy())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	k, err := orgkey.New(t.Context(), pool, r.box)
	require.NoError(t, err)
	t.Cleanup(k.Close)
	return k
}

// cut ends every connection and refuses new ones.
func (p *proxy) cut() {
	_ = p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}
