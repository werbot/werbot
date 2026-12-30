package httpsfront

import (
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// A client gets FailBurst refused login attempts (a login code or an
// access token, Werbot-Token, the server does not redeem), then one more
// every FailEvery. An app cookie never counts: an ended one is normal, and
// the server cannot tell it from an unknown one. The gateway serves one
// pool, so the client IP is the key.
const (
	FailBurst = 30
	FailEvery = 2 * time.Second
)

// errTooMany answers a client past its budget of refused attempts.
var errTooMany = errors.New("werbot: too many failed attempts, try again later")

// failures is the budget of refused login attempts of each client address.
// An attempt holds its share while in flight (take) and is charged only
// when refused (done), so parallel attempts cannot go past the budget.
// ponytail: one limiter per address, swept when a new one is added; count
// IPv6 per /64 if scans spread over addresses.
type failures struct {
	mu   sync.Mutex
	byIP map[netip.Addr]*budget
}

// budget is the limiter of one address and its attempts in flight.
type budget struct {
	lim      *rate.Limiter
	inflight int
}

// take reserves one attempt of ip at now; false: the budget is used up.
// Every true is followed by one done.
func (f *failures) take(ip netip.Addr, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.byIP[ip]
	if b == nil {
		for k, old := range f.byIP {
			if old.inflight == 0 && old.lim.TokensAt(now) >= FailBurst {
				delete(f.byIP, k)
			}
		}
		if f.byIP == nil {
			f.byIP = map[netip.Addr]*budget{}
		}
		b = &budget{lim: rate.NewLimiter(rate.Every(FailEvery), FailBurst)}
		f.byIP[ip] = b
	}
	if b.lim.TokensAt(now)-float64(b.inflight) < 1 {
		return false
	}
	b.inflight++
	return true
}

// done ends an attempt of ip that take reserved; a refused one is charged.
func (f *failures) done(ip netip.Addr, now time.Time, refused bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.byIP[ip]
	if b == nil {
		return
	}
	b.inflight--
	if refused {
		b.lim.AllowN(now, 1)
	}
}

// tooMany answers a client past its budget.
func tooMany(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(int(FailEvery/time.Second)))
	http.Error(w, errTooMany.Error(), http.StatusTooManyRequests)
}
