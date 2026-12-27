package redisconnector

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	connredis "github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// errPassLocal ends a session that passes frames through when the gateway
// would answer a command itself: no reply of its own can take a place
// there (Ruling G6).
var errPassLocal = errors.New("redis: a gateway reply after SUBSCRIBE or MONITOR ends the session")

// session is one client session after the login: its goroutine reads and
// checks the client's commands, the replies goroutine sends the
// database's frames back in order.
type session struct {
	s   *gateway.Session
	cfg *redisv1.Config
	h   gateway.SessionHooks
	g   *dbproxy.Guard
	cr  *reader
	db  *dbConn
	q   *queue
	rep *replies
	pace
	// what the session follows of the database's connection state
	dbNum          string        // the selected database, "0" at the start
	multi, aborted bool          // inside MULTI; a command of it was refused
	pass           bool          // frames pass through (after SUBSCRIBE, MONITOR)
	resp3          atomic.Bool   // RESP3 once a HELLO 3 succeeded; read by both goroutines
	out            []byte        // the canonical RESP of the command being sent
	watch          chan struct{} // closed when the client watch of a barrier ends
	shutOnce       sync.Once
}

func newSession(s *gateway.Session, cfg *redisv1.Config, h gateway.SessionHooks, g *dbproxy.Guard, db *dbConn) *session {
	c := &session{s: s, cfg: cfg, h: h, g: g, db: db, dbNum: "0", cr: newReader(bufio.NewReaderSize(s.Stream, bufSize))}
	c.t0, c.wait = time.Now(), drainTimeout
	client := pacedWriter{s.Stream, &c.pace}
	c.q = newQueue(bufio.NewWriterSize(client, bufSize))
	src := db.readAhead(&c.pace)
	c.rep = &replies{q: c.q, src: src, lim: limitOf(h), resp3: &c.resp3, log: g.Log, in: db.in, secret: s.Secret,
		drop: bufio.NewWriterSize(io.Discard, headSize), ra: db.ra, raw: client}
	return c
}

// limitOf is the reply limit of a session with hooks h: an agent's
// max_result_bytes and masking, a person's masking, else none.
func limitOf(h gateway.SessionHooks) *replyLimit {
	switch {
	case h.Limits != nil:
		return &replyLimit{max: h.Limits.MaxResultBytes, mask: h.Mask}
	case h.Mask != nil:
		return &replyLimit{mask: h.Mask}
	}
	return nil
}

// serve serves the session until either side ends; ending one side closes
// the other. When the database takes no more commands, the client gets the rest
// of its replies first.
func (c *session) serve(ctx context.Context) error {
	defer context.AfterFunc(ctx, c.shut)()
	dbErr := make(chan error, 1)
	go func() {
		err := c.rep.run()
		c.q.close()
		c.shut()
		dbErr <- err
	}()
	err := c.loop(ctx)
	if err == nil {
		err = c.flushDB()
	}
	if c.db.in.Lost(c.s.Stream) == nil {
		if err == nil { // the replies the client still waits for
			c.drain(c.q.close)
			_, _ = c.q.idle()
		}
		c.shut()
	}
	derr := <-dbErr
	c.q.unanswered(c.db.in.Sent(), c.g.Log)
	return cmp.Or(quiet(err), quiet(derr))
}

// shut closes both sides once.
func (c *session) shut() {
	c.shutOnce.Do(func() {
		c.db.close()
		_ = c.s.Stream.Close()
	})
}

// loop reads the client's commands until it leaves (nil), and sends them
// to the database once per batch: pipelining is kept.
func (c *session) loop(ctx context.Context) error {
	for {
		if c.watch != nil { // the reader is not shared with a watch
			<-c.watch
			c.watch = nil
		}
		if c.cr.r.Buffered() == 0 {
			if err := c.flushDB(); err != nil {
				return err
			}
		}
		args, err := c.cr.next()
		if err != nil {
			return c.readFailed(err)
		}
		if err := c.command(ctx, args); err != nil {
			if errors.Is(err, errPassLocal) {
				return nil
			}
			return err
		}
	}
}

// readFailed ends the session on a client read error: a command the reader
// refuses is logged and answered after the replies due before it.
func (c *session) readFailed(err error) error {
	var pe protocolError
	if errors.Is(err, io.EOF) || (!errors.As(err, &pe) && !errors.Is(err, errTooLarge)) {
		return quietEOF(err)
	}
	c.g.Log(dbproxy.Entry{T: time.Since(c.t0), Kind: "command", DB: c.dbNum, Decision: "deny", Error: err.Error()})
	if c.reply(errorReply(err.Error())) == nil {
		_, _ = c.settle()
	}
	return err
}

// flushDB sends the commands written to the database.
func (c *session) flushDB() error { return c.db.w.Flush() }

// settle sends the written commands and waits until every reply due is
// sent; it returns the head of the last barrier's reply. When the client's
// input ends meanwhile, those replies come as after its last command (drain).
func (c *session) settle() ([]byte, error) {
	if err := c.flushDB(); err != nil {
		return nil, err
	}
	if c.watch == nil && c.cr.r.Buffered() == 0 {
		w := make(chan struct{})
		c.watch = w
		go func() {
			defer close(w)
			if _, err := c.cr.r.Peek(1); err != nil {
				c.drain(c.q.close)
			}
		}()
	}
	return c.q.idle()
}

// send queues sl for the reply and writes args to the database as their
// canonical RESP (Ruling G4). sl comes first: a command longer than the write
// buffer goes out at once, and its reply may come before Write returns. Once
// frames pass through, no reply is waited for: send logs sl's line itself.
func (c *session) send(args [][]byte, sl slot) error {
	c.out = connredis.AppendCommand(c.out[:0], args)
	sl.end = c.db.in.Sent() + int64(c.db.w.Buffered()+len(c.out))
	if !c.pass {
		if err := c.room(); err != nil {
			return err
		}
		if err := c.q.add(sl); err != nil {
			return err
		}
	}
	_, err := c.db.w.Write(c.out)
	if cap(c.out) > keepBuf {
		c.out = nil
	}
	if err == nil && c.pass { // its line needs no reply, but the database must have it
		if err = c.flushDB(); err == nil {
			c.g.Log(sl.e)
		}
	}
	c.pass = c.pass || sl.pass
	return err
}

// reply sends the gateway's reply p in its turn.
func (c *session) reply(p []byte) error {
	if c.pass {
		return errPassLocal
	}
	if err := c.room(); err != nil {
		return err
	}
	return c.q.local(p)
}

// room sends the written commands before a full queue makes the session
// wait for their replies.
func (c *session) room() error {
	if c.q.full() {
		return c.flushDB()
	}
	return nil
}

// errorReply is the RESP error of the gateway's text msg (CR and LF as spaces).
func errorReply(msg string) []byte {
	return []byte("-ERR " + strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ' '
		}
		return r
	}, msg) + "\r\n")
}

// quiet is err unless it only tells that a side closed.
func quiet(err error) error {
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, errClosed) {
		return nil
	}
	return quietEOF(err)
}

func quietEOF(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}
	return err
}
