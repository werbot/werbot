package gateway

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// checkPanicked is the error of a check of a target that panicked.
const checkPanicked = "internal error"

// panicCounter counts the recovered panics of the gateway.
func panicCounter(reg *metrics.Registry) *metrics.Counter {
	return reg.Counter("werbot_gateway_panics_total", "Panics recovered by the gateway.")
}

// notePanic counts and logs r, just recovered: the stack, and the text only of an error of the
// Go runtime. Any other value may hold what a client or a target sent, so its type is logged.
func notePanic(n *metrics.Counter, log *slog.Logger, msg string, r any, attrs ...any) {
	text := fmt.Sprintf("%T", r)
	if err, ok := r.(runtime.Error); ok {
		text = err.Error()
	}
	n.Inc()
	log.Error(msg, append(attrs, "panic", text, "stack", string(debug.Stack()))...)
}

// recoverCheck is deferred in a check of resource id: a panic fails that check only, failed
// sets its result.
func recoverCheck(n *metrics.Counter, id uuid.UUID, failed func()) {
	if r := recover(); r != nil {
		notePanic(n, slog.Default(), "gateway: check of a resource panicked", r, "resource_id", id)
		failed()
	}
}

// errConnPanic refuses a handshake step that panicked.
var errConnPanic = errors.New("internal error")

// recoverConn is deferred where the SSH library runs code of the gateway on a goroutine of its
// own: a panic closes the connection of ctx, which gives back all it held. err, nil for none,
// is the result of the caller. The close may wait for the client, so nobody waits for it, but
// for the handler of a session channel: the library sends exit status 0 once that returns.
func recoverConn(ctx ssh.Context, err *error) {
	r := recover()
	if r == nil {
		return
	}
	if err != nil {
		*err = errConnPanic
	}
	cw := connWindowOf(ctx)
	notePanic(cw.h.p.panics, cw.h.log, "ssh: connection closed: panic", r, "user_id", personOf(ctx))
	go func() { _ = cw.conn.Close() }()
	if c, ok := ctx.(*channelContext); ok {
		<-c.Done()
	}
}
