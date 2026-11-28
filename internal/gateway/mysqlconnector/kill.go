package mysqlconnector

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/google/uuid"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// killWait bounds the KILL QUERY the gateway sends after a cut reply.
const killWait = 5 * time.Second

// threadOfOther refuses a KILL of another session's database thread (Ruling O3).
const threadOfOther = "werbot: query denied: thread belongs to another session"

// killTarget is a live session as a KILL sees it: its user and resource,
// the database thread of its connection and its querylog.
type killTarget struct {
	user, resource uuid.UUID
	thread         uint32
	cancel         func(text string) // logs a KILL another session translated to this one
}

// kills are the live sessions of this gateway by the connection id of
// their handshake, which go-mysql numbers process-wide.
var kills = struct {
	sync.Mutex
	m map[uint32]killTarget
}{m: map[uint32]killTarget{}}

// register adds the session, logged in under handshake id; unregister
// removes it.
func (c *session) register(id uint32) {
	t := killTarget{user: c.s.User.ID, resource: c.s.Resource.ID, thread: c.db.GetConnectionID(),
		cancel: func(text string) { c.g.Log(dbproxy.Entry{T: time.Since(c.t0), Kind: "cancel", Text: text}) }}
	kills.Lock()
	kills.m[id] = t
	kills.Unlock()
	c.gwID = id
}

func (c *session) unregister() {
	if c.gwID != 0 {
		kills.Lock()
		delete(kills.m, c.gwID)
		kills.Unlock()
	}
}

// killRE is a KILL of one thread id.
var killRE = regexp.MustCompile(`(?i)^\s*KILL(\s+QUERY|\s+CONNECTION)?\s+(\d+)\s*;?\s*$`)

// parseKill reads a KILL of one thread id: the id and the modifier as typed
// (" QUERY", " CONNECTION" or "").
func parseKill(text string) (id uint32, mod string, ok bool) {
	t := strings.TrimLeft(text, " \t\n\r\f")
	if len(t) < 4 || !strings.EqualFold(t[:4], "kill") { // most texts: no regexp
		return 0, "", false
	}
	m := killRE.FindStringSubmatch(text)
	if m == nil {
		return 0, "", false
	}
	n, err := strconv.ParseUint(m[2], 10, 32)
	return uint32(n), m[1], err == nil
}

// killText is text as the session runs it. A client's Ctrl-C kills by the
// id of the gateway's handshake, not by the database thread: a KILL of the
// handshake id of a live session of the same user and resource names that
// session's thread; cancel logs it in that session once the KILL is
// allowed. A KILL of the thread of another user's or resource's live
// session is refused; any other id goes as typed (Ruling R5).
func (c *session) killText(text string) (out, refusal string, cancel func()) {
	id, mod, ok := parseKill(text)
	if !ok {
		return text, "", noCancel
	}
	t, translated, foreign := c.lookupKill(id)
	switch {
	case translated:
		return "KILL" + mod + " " + strconv.FormatUint(uint64(t.thread), 10), "", func() { t.cancel(text) }
	case foreign:
		return text, threadOfOther, noCancel
	}
	return text, "", noCancel
}

func noCancel() {}

// lookupKill looks id up: the session of handshake id of the same user and
// resource (translated), else whether id is the database thread only of
// sessions of another user or resource (foreign).
func (c *session) lookupKill(id uint32) (t killTarget, translated, foreign bool) {
	kills.Lock()
	defer kills.Unlock()
	if t, ok := kills.m[id]; ok && c.owns(t) {
		return t, true, false
	}
	own := false
	// ponytail: a scan of the live sessions per KILL; index them by thread if KILLs get frequent
	for _, t := range kills.m {
		if t.thread == id {
			own = own || c.owns(t)
			foreign = foreign || !c.owns(t)
		}
	}
	return killTarget{}, false, foreign && !own
}

// owns reports a session of the session's user and resource.
func (c *session) owns(t killTarget) bool {
	return t.user == c.s.User.ID && t.resource == c.s.Resource.ID
}

// startKill sends KILL QUERY thread on a connection of its own as l, off
// the session's goroutine, which still drains the cut reply; the loop
// joins it before the next command (Ruling G4). A failed kill is logged.
func (c *session) startKill(ctx context.Context, l dbLogin, thread uint32) {
	done := make(chan struct{})
	c.killing = done
	go func() {
		defer close(done)
		if err := killQuery(ctx, c.s.Dial, c.cfg, l, thread); err != nil {
			slog.Warn("mysql: kill after a cut reply failed", "resource", c.s.Resource.Name, "error", l.Secret.Redact(err.Error()))
		}
	}()
}

// joinKill waits for the kill of the last cut reply, if any.
func (c *session) joinKill() {
	if c.killing != nil {
		<-c.killing
		c.killing = nil
	}
}

// killQuery logs in as l (no database) through dial and kills the running
// query of thread, within killWait. A thread that ended meanwhile is no
// error.
func killQuery(ctx context.Context, dial client.Dialer, cfg *mysqlv1.Config, l dbLogin, thread uint32) (err error) {
	defer recoverLogin(&err)
	ctx, cancel := context.WithTimeout(ctx, killWait)
	defer cancel()
	l.DB = ""
	cl, err := dialDB(ctx, dial, cfg, l)
	if err != nil {
		return err
	}
	d := newDBSide(cl)
	defer d.quit()
	defer context.AfterFunc(ctx, d.close)()
	err = d.query("KILL QUERY "+strconv.FormatUint(uint64(thread), 10), nil)
	if me, ok := errors.AsType[*mysql.MyError](err); ok && me.Code == mysql.ER_NO_SUCH_THREAD {
		return nil
	}
	return err
}
