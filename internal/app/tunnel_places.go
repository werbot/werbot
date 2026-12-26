package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"

	"github.com/werbot/werbot/internal/session"
)

// startsAtOnce is how many session starts of one person in one organization a replica
// records at once, startsInAll how many in all organizations: each holds the account and the
// membership until its commit, and whoever ends the access waits for them. maxQueuedStarts is
// how many more of the person wait in one organization, about as many as a slow server records
// before their calls end. blindWait is how long a start waits whose gateway does not decide
// the session again afterwards (session.Rechecks).
const (
	startsAtOnce    = 2
	startsInAll     = 4
	maxQueuedStarts = 256
	blindWait       = time.Second
)

// errTooManyStarts refuses a start past maxQueuedStarts or blindWait. The gateway reads
// Unavailable as a call to try again, not as a denial.
var errTooManyStarts = connect.NewError(connect.CodeUnavailable, errors.New("too many starts at once, try again"))

// startPlaces are the places of the starts of each person. A start takes a place of the
// person in its organization first and then one of the person in all: what holds up the
// starts in one organization leaves places for the others.
// ponytail: two organizations of the person can take all places in common; places for each
// organization alone when that matters.
type startPlaces struct {
	mu sync.Mutex
	of map[placeKey]*placeQueue // only of whom a start is under way
}

type placeKey struct{ org, user uuid.UUID } // org is uuid.Nil for all organizations

type placeQueue struct {
	places *semaphore.Weighted // first come, first served
	starts int                 // with a place or waiting for one
}

func newStartPlaces() *startPlaces { return &startPlaces{of: map[placeKey]*placeQueue{}} }

// take waits for the places of a start of user in org until ctx ends; done gives them back.
func (p *startPlaces) take(ctx context.Context, org, user uuid.UUID) (done func(), err error) {
	leaveOrg, err := p.enter(ctx, placeKey{org, user}, startsAtOnce, startsAtOnce+maxQueuedStarts)
	if err != nil {
		return nil, err
	}
	leave, err := p.enter(ctx, placeKey{uuid.Nil, user}, startsInAll, 0)
	if err != nil {
		leaveOrg()
		return nil, err
	}
	return func() { leave(); leaveOrg() }, nil
}

// enter waits for one of the places of key until ctx ends, unless most starts are there; 0: no bound.
func (p *startPlaces) enter(ctx context.Context, key placeKey, places int64, most int) (leave func(), err error) {
	p.mu.Lock()
	q := p.of[key]
	if q == nil {
		q = &placeQueue{places: semaphore.NewWeighted(places)}
		p.of[key] = q
	}
	if most > 0 && q.starts >= most {
		p.mu.Unlock()
		return nil, errTooManyStarts
	}
	q.starts++
	p.mu.Unlock()
	if q.places.Acquire(ctx, 1) != nil { // only the end of ctx
		p.gone(key, q)
		return nil, context.Cause(ctx)
	}
	return func() { q.places.Release(1); p.gone(key, q) }, nil
}

// gone takes a start out of q, and q out of the map after the last one.
func (p *startPlaces) gone(key placeKey, q *placeQueue) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if q.starts--; q.starts == 0 {
		delete(p.of, key)
	}
}

// startPlaced is session.Service.Start in a place of the person, for an agent of its
// sponsor. Only the wait for the place ends with wait, which ends with ctx or before it. The
// place comes before the connection and before every check of the start, which reads the
// membership, the run and the policy for support as they are after the wait.
func (s tunnelSessions) startPlaced(ctx, wait context.Context, start session.Start) (uuid.UUID, error) {
	blind := sync.OnceValue(func() bool { ok, _ := s.Rechecks(ctx, start.OrgID, start.InstanceID); return !ok }) // also after a failed read
	wait, cancel := context.WithCancelCause(wait)
	defer cancel(nil)
	limit := time.AfterFunc(blindWait, func() {
		if blind() {
			cancel(errTooManyStarts)
		}
	})
	done, err := s.starts.take(wait, start.OrgID, start.UserID)
	waited := !limit.Stop()
	if err != nil {
		return uuid.Nil, err
	}
	defer done()
	if waited && blind() {
		return uuid.Nil, errTooManyStarts
	}
	return s.Service.Start(ctx, start)
}
