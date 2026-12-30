package dbx

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// placeWait is the longest a call waits for its place.
const placeWait = 5 * time.Second

// ErrNoPlace says that a call got no place in time and has not begun. It has the SQLSTATE
// of a wait for a lock that was given up, for whoever tries again (apperr.IsBusy).
var ErrNoPlace error = noPlace{fmt.Errorf("too many calls of this kind at the moment, nothing has changed, try again later: %w", apperr.ErrUnavailable)}

type noPlace struct{ error }

func (e noPlace) Unwrap() error  { return e.error }
func (noPlace) SQLState() string { return "55P03" }

// Places let only a part of the connections of a pool go to one kind of calls: those that
// keep a connection while they wait for somebody else, a vendor or the locks of a member, and
// those that come in any number (ReadPlaces). The others find a connection meanwhile. A call
// takes its place before its connection and before any lock, so nobody waits for a place who
// has what another one waits for. An approval hook waits for a second one, of the few
// connections beside the pool: who has that needs nothing else. Each replica counts for itself.
type Places struct {
	all  chan struct{} // holds one token for each call that has its place
	each []int         // the most of each owner that Do names

	mu sync.Mutex
	of map[uuid.UUID]*places // only of those who have or wait for a place
}

// places are those of one organization or person.
type places struct {
	taken chan struct{}
	calls int // that have or wait for one
}

// NewPlaces returns all places. The calls of one owner, an organization or a person, have
// at most each of them, with one number for each owner that Do names.
func NewPlaces(all int, each ...int) *Places {
	return &Places{all: make(chan struct{}, all), each: each, of: map[uuid.UUID]*places{}}
}

// RequestPlaces are a quarter of pool, for new access requests that may ask a vendor. An
// organization, whose vendor may not answer, has at most half of them.
func RequestPlaces(pool *pgxpool.Pool) *Places {
	all := max(1, conns(pool)/4)
	return NewPlaces(all, max(1, all/2))
}

// EmergencyPlaces are an eighth of pool, for break-glass requests that may ask a vendor:
// they wait for no other request. A person has one, an organization at most half of them.
func EmergencyPlaces(pool *pgxpool.Pool) *Places {
	all := max(1, conns(pool)/8)
	return NewPlaces(all, 1, max(1, all/2))
}

// MemberPlaces are a fifth of pool, for changes of members and accounts. An organization
// has one: each change locks its owners, so a second one would only wait for the first.
func MemberPlaces(pool *pgxpool.Pool) *Places { return NewPlaces(max(1, conns(pool)/5), 1) }

// GroupPlaces are a tenth of pool, for changes of the groups of a directory. An organization
// has one. A group of thousands takes many seconds, so it has none of MemberPlaces: whoever
// removes a member meanwhile does not wait for it.
func GroupPlaces(pool *pgxpool.Pool) *Places { return NewPlaces(max(1, conns(pool)/10), 1) }

// ReadPlaces are a fifth of pool, at least two, for the reads before a session starts and for
// the logins and checks of application sessions. They wait for nobody else, or only shortly
// (tunnel.appLockWait), so a place is free again in the time of a few queries: with the
// smallest pool they and all others take turns on what the calls that wait leave of it. Each lane of a
// person, such as the sign-ins from one address, has a quarter of them, so has the person
// in all; an organization has at most half.
func ReadPlaces(pool *pgxpool.Pool) *Places {
	all := max(2, conns(pool)/5)
	return NewPlaces(all, max(1, all/4), max(1, all/4), max(1, all/2))
}

// DecisionPlaces are for new requests for support access and the decisions about them,
// which hold the account of the requester while they wait for others: an organization has
// one. So has a person in an organization for sign-ins through its identity providers. All of them together have no other limit than pool: each is short (Within).
func DecisionPlaces(pool *pgxpool.Pool) *Places { return NewPlaces(max(1, conns(pool)), 1) }

// conns is the size of pool; 0 without one (unit tests).
func conns(pool *pgxpool.Pool) int {
	if pool == nil {
		return 0
	}
	return int(pool.Config().MaxConns)
}

// Do runs fn in a place of the owners who, the smallest first. Calls get their places in
// the order in which they came. After placeWait it is ErrNoPlace, and the error of ctx
// when that ends first; fn has not run then.
func (p *Places) Do(ctx context.Context, who []uuid.UUID, fn func() error) error {
	var queues []chan struct{} // the own ones first: a queue of one does not hold up others
	for i, id := range who {
		own := p.join(id, p.each[i])
		defer p.leave(id, own)
		queues = append(queues, own.taken)
	}
	wait, cancel := context.WithTimeout(ctx, placeWait)
	defer cancel()
	for _, taken := range append(queues, p.all) {
		select {
		case taken <- struct{}{}:
			defer func() { <-taken }()
		case <-wait.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			return ErrNoPlace
		}
	}
	return fn()
}

func (p *Places) join(who uuid.UUID, each int) *places {
	p.mu.Lock()
	defer p.mu.Unlock()
	own := p.of[who]
	if own == nil {
		own = &places{taken: make(chan struct{}, each)}
		p.of[who] = own
	}
	own.calls++
	return own
}

func (p *Places) leave(who uuid.UUID, own *places) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if own.calls--; own.calls == 0 {
		delete(p.of, who)
	}
}
