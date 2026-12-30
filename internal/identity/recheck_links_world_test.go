package identity

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	testAfter    = 50 * time.Minute // oidclogin.RecheckAfter
	testInterval = 10 * time.Minute // oidclogin.RecheckInterval
	testTimeout  = 5 * time.Minute  // of a run
)

type testLink struct {
	LinkID
	checked time.Time // claimed
	asked   []time.Time
}

// linkWorld is a store of links and the providers they belong to, in the time of a bubble.
type linkWorld struct {
	mu      sync.Mutex
	links   []*testLink
	answer  map[uuid.UUID]time.Duration // of a provider; none: 100 ms
	fail    map[LinkID]error
	running map[uuid.UUID]int
	most    map[uuid.UUID]int // calls at once
	mostAll int
	claims  int
}

func newLinkWorld() *linkWorld {
	return &linkWorld{answer: map[uuid.UUID]time.Duration{}, fail: map[LinkID]error{}, running: map[uuid.UUID]int{}, most: map[uuid.UUID]int{}}
}

// add gives the world n links of a new provider that answers within answer, checked age ago.
func (w *linkWorld) add(n int, age, answer time.Duration) uuid.UUID {
	idp := uuid.New()
	w.answer[idp] = answer
	for i := range n {
		w.links = append(w.links, &testLink{LinkID: LinkID{idp, fmt.Sprintf("sub-%d", i)}, checked: time.Now().Add(-age)})
	}
	return idp
}

func (w *linkWorld) check() LinkCheck[*testLink] {
	return LinkCheck[*testLink]{ID: func(l *testLink) LinkID { return l.LinkID }, Claim: w.claim, Check: w.ask, Release: func(ctx context.Context, l *testLink) error {
		select { // a round trip or more to the database
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
		l.checked = time.Now().Add(-testAfter - time.Nanosecond)
		return nil
	}}
}

func (w *linkWorld) claim(context.Context) ([]*testLink, error) {
	w.claims++
	var due []*testLink
	for _, l := range w.links {
		if time.Since(l.checked) > testAfter {
			due = append(due, l)
		}
	}
	slices.SortStableFunc(due, func(a, b *testLink) int { return a.checked.Compare(b.checked) })
	due = due[:min(100, len(due))]
	for _, l := range due {
		l.checked = time.Now()
	}
	return due, nil
}

func (w *linkWorld) ask(ctx context.Context, l *testLink) error {
	w.mu.Lock()
	l.asked = append(l.asked, time.Now())
	w.running[l.IDP]++
	w.most[l.IDP] = max(w.most[l.IDP], w.running[l.IDP])
	all := 0
	for _, n := range w.running {
		all += n
	}
	w.mostAll = max(w.mostAll, all)
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.running[l.IDP]--
		w.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(w.answer[l.IDP]):
	}
	if l.Subject == "panic" {
		panic("the connector")
	}
	return w.fail[l.LinkID]
}

// run is one run of the job.
func (w *linkWorld) run(t *testing.T) (time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()
	start := time.Now()
	err := w.check().Run(ctx)
	require.NoError(t, ctx.Err(), "a run ends by itself")
	return time.Since(start), err
}

func (w *linkWorld) asked(idp uuid.UUID) (n int) {
	for _, l := range w.links {
		if l.IDP == idp {
			n += len(l.asked)
		}
	}
	return n
}

// due are the links that the next run claims.
func (w *linkWorld) due(idp uuid.UUID) (n int) {
	for _, l := range w.links {
		if l.IDP == idp && time.Since(l.checked) > testAfter {
			n++
		}
	}
	return n
}
