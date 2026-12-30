package gateway

import (
	"log/slog"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// Limits of the connections whose sign-in is not finished: up to loginsFree every new
// one gets in, from there on it is refused with a chance that grows to 1 at loginsMax.
const (
	loginsFree = 256
	loginsMax  = 1024
)

// loginOverKey holds the func() that gives the place of a connection in loginLimit back.
type loginOverKey struct{}

// loginLimit bounds the connections of a gateway whose sign-in is not finished, as
// MaxStartups of OpenSSH does. It counts them together on every listener and not by
// address: behind a load balancer all of them may come from one.
type loginLimit struct {
	open    atomic.Int64
	chance  func() float64 // in [0, 1); tests have their own
	refused *metrics.Counter
	log     *slog.Logger
	logged  rate.Sometimes
}

func newLoginLimit(reg *metrics.Registry, log *slog.Logger) *loginLimit {
	if reg == nil {
		reg = metrics.NewRegistry()
	}
	return &loginLimit{chance: rand.Float64, log: log, logged: rate.Sometimes{Interval: windowLogEvery},
		refused: reg.Counter("werbot_gateway_ssh_logins_refused_total", "SSH connections refused because too many sign-ins were not finished.")}
}

// take counts a connection until over is called, once or more often; nil: refused.
func (l *loginLimit) take() (over func()) {
	before := l.open.Add(1) - 1
	if l.chance() >= float64(before-loginsFree)/(loginsMax-loginsFree) {
		return sync.OnceFunc(func() { l.open.Add(-1) })
	}
	l.open.Add(-1)
	l.refused.Inc()
	// without the client's address: behind a balancer it is still to be read from the connection
	l.logged.Do(func() { l.log.Warn("ssh: connection refused: too many sign-ins are not finished", "open", before) })
	return nil
}

// guard is next for the connections that get a place; gliderlabs closes the others.
func (l *loginLimit) guard(next ssh.ConnCallback) ssh.ConnCallback {
	return func(ctx ssh.Context, conn net.Conn) net.Conn {
		over := l.take()
		if over == nil {
			return nil
		}
		ctx.SetValue(loginOverKey{}, over)
		return next(ctx, conn)
	}
}

// loginOver gives the place of the connection of ctx back.
func loginOver(ctx ssh.Context) {
	if over, ok := ctx.Value(loginOverKey{}).(func()); ok {
		over()
	}
}

// loginDone is the AuthLogCallback of ctx: the attempt without an error ends the sign-in.
func loginDone(ctx ssh.Context) func(gossh.ConnMetadata, string, error) {
	return func(_ gossh.ConnMetadata, _ string, err error) {
		if err == nil {
			loginOver(ctx)
		}
	}
}
