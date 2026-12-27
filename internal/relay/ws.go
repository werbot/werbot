package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// wsReadLimit bounds one browser message; a larger one closes the stream
// with 1009.
const wsReadLimit = 64 << 10

// Close codes of browser WebSockets by stream close reason.
var closeCodes = map[string]websocket.StatusCode{
	ReasonClosed:       websocket.StatusNormalClosure,
	ReasonDenied:       4003,
	ReasonNotFound:     4004,
	ReasonLimit:        4008,
	"mfa_required":     4001,
	ReasonUserLimit:    4008,
	ReasonSupportEnded: 4003,
}

// CloseCode is the WebSocket close code of a stream close reason; 1011 for
// error and any reason it does not know.
func CloseCode(reason string) websocket.StatusCode {
	if c, ok := closeCodes[reason]; ok {
		return c
	}
	return websocket.StatusInternalError
}

// errorCode is the close code and reason of a stream that failed to open.
// An unknown resource of a terminal looks like a denied one.
func errorCode(err error, terminal bool) (websocket.StatusCode, string) {
	if _, ok := errors.AsType[heldError](err); ok {
		return CloseCode(ReasonHeld), ReasonHeld
	}
	switch {
	case errors.Is(err, ErrLimit): // wraps ErrUnavailable
		return CloseCode(ReasonLimit), ReasonLimit
	case errors.Is(err, ErrUserLimit):
		return CloseCode(ReasonUserLimit), ReasonUserLimit
	case errors.Is(err, ErrAwaitTimeout), errors.Is(err, errNotRunning): // wrap ErrUnavailable
		return websocket.StatusInternalError, ReasonError
	case errors.Is(err, apperr.ErrUnavailable):
		return websocket.StatusInternalError, "Gateway is unavailable"
	case errors.Is(err, apperr.ErrNotFound) && !terminal:
		return CloseCode(ReasonNotFound), ReasonNotFound
	case errors.Is(err, apperr.ErrNotFound), errors.Is(err, apperr.ErrPermissionDenied):
		return CloseCode(ReasonDenied), ReasonDenied
	}
	return websocket.StatusInternalError, ReasonError
}

// WebSocketHandler serves the browser streams GET /api/terminal
// (?resource=&cols=&rows=), GET /api/sessions/{id}/live and GET
// /api/sessions/{id}/moderate (?ticket=). It refuses a
// request whose Origin is not the origin of Config.WebURL (403), without a
// principal (401) or of an agent (403) before the upgrade.
func (r *Relay) WebSocketHandler() http.Handler {
	want := Origin(r.cfg.WebURL)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/terminal", r.serveTerminal)
	mux.HandleFunc("GET /api/sessions/{id}/live", r.serveLive)
	mux.HandleFunc("GET /api/sessions/{id}/moderate", r.serveModerate)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if want == "" || Origin(req.Header.Get("Origin")) != want {
			r.reject("origin")
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		p, err := principal.Require(req.Context())
		if err != nil {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		if p.IsAgent() { // agents never get an interactive shell or a live view
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, req)
	})
}

// Origin is scheme://host[:port] of an http(s) URL in lower case without
// the scheme's default port; "" for anything else. Compare two origins by
// their Origin, never as given.
func Origin(s string) string {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Host)
	if p := u.Port(); (u.Scheme == "https" && p == "443") || (u.Scheme == "http" && p == "80") {
		host = strings.TrimSuffix(host, ":"+p)
	}
	return u.Scheme + "://" + host
}

func (r *Relay) serveTerminal(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	cols, okC := dimension(q, "cols", 80, maxCols)
	rows, okR := dimension(q, "rows", 24, maxRows)
	if !okC || !okR {
		http.Error(w, "cols must be 1-500 and rows 1-200", http.StatusBadRequest)
		return
	}
	p, _ := principal.From(req.Context())
	r.serveWS(w, req, kindTerminal, func(ctx context.Context) (Pipe, error) {
		return r.Terminal(ctx, p, q.Get("resource"), cols, rows)
	})
}

// dimension is the window size in query key, def when absent; false when
// it is not an integer in 1..limit.
func dimension(q url.Values, key string, def, limit int) (int, bool) {
	if !q.Has(key) {
		return def, true
	}
	n, err := strconv.Atoi(q.Get(key))
	return n, err == nil && n >= 1 && n <= limit
}

func (r *Relay) serveLive(w http.ResponseWriter, req *http.Request) {
	p, _ := principal.From(req.Context())
	r.serveWS(w, req, kindLive, func(ctx context.Context) (Pipe, error) {
		id, err := uuid.Parse(req.PathValue("id"))
		if err != nil {
			return nil, apperr.ErrNotFound
		}
		return r.Observe(ctx, p, id)
	})
}

// wsKind is what a client's stream carries each way.
type wsKind uint8

const (
	kindTerminal wsKind = iota // keystrokes and resizes in; output out
	kindLive                   // nothing in; output and window sizes out
	kindModerate               // moderator commands in; output, window sizes and moderation events out
	kindSSH                    // bytes both ways, nothing else
)

// watches reports whether k only watches a session: it gets the window sizes
// and sends no bytes.
func (k wsKind) watches() bool { return k == kindLive || k == kindModerate }

// serveWS upgrades the request, opens its stream and pumps both ways until
// either side ends; a stream that fails to open closes with errorCode.
func (r *Relay) serveWS(w http.ResponseWriter, req *http.Request, kind wsKind, open func(context.Context) (Pipe, error)) {
	conn, err := websocket.Accept(w, req, &websocket.AcceptOptions{InsecureSkipVerify: true}) // Origin checked by WebSocketHandler, no matter to SSHHandler
	if err != nil {
		return // Accept answered the request
	}
	conn.SetReadLimit(wsReadLimit)
	ctx := req.Context()
	pipe, err := open(ctx)
	if err != nil {
		code, reason := errorCode(err, kind == kindTerminal)
		if reason == ReasonError && !errors.Is(err, apperr.ErrUnavailable) { // timeout or not running: expected
			r.log.Warn("relay: stream not opened", "error", err)
		}
		_ = conn.Close(code, reason)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	if p, _ := principal.From(ctx); kind.watches() && p.SupportRequestID != nil {
		left, reason := r.checkAccess(ctx, p, accessCheck) // before the view shows anything
		if left <= 0 {
			_ = pipe.Close(reason)
			_ = conn.Close(CloseCode(reason), reason)
			return
		}
		wg.Go(func() { r.endWithAccess(ctx, p, pipe, left) })
	}
	if kind == kindTerminal {
		pipe = limitInput(ctx, pipe, conn)
	}
	wg.Go(func() { toBrowser(ctx, conn, pipe, kind) })
	var blocked atomic.Bool
	wg.Go(func() { r.pingBrowser(ctx, conn, pipe, &blocked) })
	fromBrowser(ctx, conn, pipe, kind, &blocked)
	// From here only the handshake of a Close reads. It waits without a limit for
	// the rest of a message that a lost client sent in part.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second))
	_ = pipe.Close(ReasonClosed)
	cancel() // ends pingBrowser; toBrowser ends with the stream
	wg.Wait()
}

// resizeMsg is a window change: from the terminal's browser, to a live view.
type resizeMsg struct {
	Type string `json:"type"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// toBrowser copies the stream to the browser until the stream ends, then
// closes the WebSocket with the stream's reason; only a moderator gets
// moderation events. A failed write closes the stream; it is still read to
// its end.
func toBrowser(ctx context.Context, conn *websocket.Conn, pipe Pipe, kind wsKind) {
	for {
		d, cols, rows, cmd, err := pipe.Read()
		if err != nil {
			reason := reasonOf(err)
			_ = conn.Close(CloseCode(reason), reason)
			return
		}
		switch {
		case cmd != nil && kind == kindModerate:
			err = conn.Write(ctx, websocket.MessageText, moderationText(cmd))
		case cmd != nil:
		case cols > 0 && kind.watches():
			b, _ := json.Marshal(resizeMsg{Type: "resize", Cols: cols, Rows: rows}) // ints only: never fails
			err = conn.Write(ctx, websocket.MessageText, b)
		case cols > 0: // a terminal's browser sets its own window, an SSH client in the SSH session
		default:
			err = conn.Write(ctx, websocket.MessageBinary, d)
		}
		if err != nil {
			_ = pipe.Close(ReasonClosed)
		}
	}
}

// fromBrowser copies the terminal's keystrokes and in-bounds resizes, or a
// moderator's commands, to the stream until the browser goes; a live view
// drops all browser input, and malformed text is skipped. An SSH client sends
// its connection's bytes, any text is skipped. While the gateway does not take
// a message, probeBlocked watches the client; for a terminal blocked is set too.
func fromBrowser(ctx context.Context, conn *websocket.Conn, pipe Pipe, kind wsKind, blocked *atomic.Bool) {
	for {
		typ, b, err := conn.Read(ctx)
		if err != nil {
			return
		}
		stop := probeBlocked(ctx, conn, pipe)
		blocked.Store(kind == kindTerminal) // only there it is a program that does not read
		err = forward(pipe, kind, typ, b)
		blocked.Store(false)
		stop()
		if err != nil {
			return
		}
	}
}

// forward sends one message of the client to the stream.
func forward(pipe Pipe, kind wsKind, typ websocket.MessageType, b []byte) error {
	switch {
	case kind == kindModerate && typ == websocket.MessageText:
		if c, ok := parseModeratorText(b); ok {
			return pipe.Command(c)
		}
	case kind.watches():
	case typ == websocket.MessageBinary:
		return pipe.Write(b)
	case kind == kindTerminal:
		if cols, rows, ok := parseResize(b); ok {
			return pipe.Resize(cols, rows)
		}
	}
	return nil
}

// parseResize reads a resize message with an in-bounds window.
func parseResize(b []byte) (cols, rows int, ok bool) {
	var m resizeMsg
	if json.Unmarshal(b, &m) != nil || m.Type != "resize" {
		return 0, 0, false
	}
	return m.Cols, m.Rows, inWindow(m.Cols, m.Rows)
}
