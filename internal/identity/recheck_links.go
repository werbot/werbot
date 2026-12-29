package identity

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

// The limits of one LinkCheck in a run of idp.recheck.
const (
	// linkCalls is how many links are at work at once: goroutines, and as many connections of
	// the pool at the most. A link needs one only for the moment that its answer is applied.
	linkCalls = 16
	// linkCallsPerIDP of them go to one provider. It serves the logins of its people at the
	// same time and may limit the rate of a client.
	linkCallsPerIDP = 4
	// linkTime is for one link: 10 s for the discovery, 10 s for the answer and about 10 s to
	// apply it. No call begins when less than that and linkGiveBack is left of a run.
	linkTime     = 30 * time.Second
	linkGiveBack = 15 * time.Second
)

// ErrNoAnswer says that a provider did not answer about a link.
var ErrNoAnswer = errors.New("no answer of the identity provider")

// LinkID names a link: a person at an identity provider.
type LinkID struct {
	IDP     uuid.UUID
	Subject string
}

// LinkCheck checks the stale links L of one kind of identity providers.
type LinkCheck[L any] struct {
	ID func(L) LinkID
	// Claim returns the next stale links, those that were not checked for the longest time
	// first, and marks them as checked. None: there are no more.
	Claim func(ctx context.Context) ([]L, error)
	// Check asks the provider about a link and applies the answer; links run beside each
	// other. ErrNotSignedOut says that the answer is not applied, ErrNoAnswer that there is
	// none. Its ctx goes on when the server stops: an answer may bring the next token.
	Check func(ctx context.Context, l L) error
	// Release makes a claimed link due in the next run.
	Release func(ctx context.Context, l L) error
}

// Run checks all stale links until none is left or the time of ctx is nearly over, those of
// each provider the oldest first. The providers are asked beside each other within the limits
// above, each with one call until it has answered for the first time. A free place goes to the
// provider whose calls took the least time so far, so slow ones do not hold up the others. One
// that does not answer the first call, or whose calls fail linkCallsPerIDP times in a row, is
// left alone for the rest of the run: when the database is away, an answer and the next token in
// it are lost. A link is asked for once in a run: one that was claimed and not asked for, or
// whose answer is not applied, is released at the end or when ctx ends. Run returns the errors;
// one of a link does not stop the others.
func (c LinkCheck[L]) Run(ctx context.Context) (err error) {
	defer notPanic(&err)
	r := &linkRun[L]{LinkCheck: c, met: map[LinkID]bool{}, idps: map[uuid.UUID]*linkIDP[L]{}}
	for r.claim(ctx) {
	}
	answers, stop := make(chan linkAnswer[L], linkCalls), ctx.Done()
	for calls := 0; ; {
		if idp := r.next(); idp != nil && calls < linkCalls && timeLeft(ctx) {
			calls++
			idp.calls++
			l := idp.links[0]
			idp.links = idp.links[1:]
			go func() { answers <- r.ask(ctx, idp, l) }()
			continue
		}
		if calls == 0 {
			break
		}
		select {
		case a := <-answers:
			r.take(a)
			calls--
		case <-stop: // the server waits a few seconds only, maybe less than the calls need
			stop = nil
			r.errs = append(r.errs, r.release(ctx))
		}
	}
	return errors.Join(append(r.errs, r.release(ctx))...)
}

// notPanic, deferred, makes a panic of a connector the error err: no River worker is above
// the goroutines of a run, so it would end the server.
func notPanic(err *error) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("idp recheck: panic: %v", p)
	}
}

// timeLeft reports whether a call may still begin.
func timeLeft(ctx context.Context) bool {
	end, ok := ctx.Deadline()
	return ctx.Err() == nil && (!ok || time.Until(end) > linkTime+linkGiveBack)
}

// linkRun is a Run. Only the goroutine of Run uses it, but for ask.
type linkRun[L any] struct {
	LinkCheck[L]
	met   map[LinkID]bool
	idps  map[uuid.UUID]*linkIDP[L]
	order []*linkIDP[L] // by their oldest link
	busy  []L           // whose answer is not applied
	errs  []error
}

// linkIDP is a provider in a run.
type linkIDP[L any] struct {
	links    []L // that wait
	calls    int // that go on
	took     time.Duration
	answered bool
	failed   int // calls in a row without an answer that could be applied
}

type linkAnswer[L any] struct {
	idp  *linkIDP[L]
	link L
	took time.Duration
	err  error
}

// claim adds the next links and reports whether there may be more. A link that comes again was
// not claimed, so the ones after it would not come either.
func (r *linkRun[L]) claim(ctx context.Context) (more bool) {
	if !timeLeft(ctx) {
		return false
	}
	links, err := r.Claim(ctx)
	r.errs = append(r.errs, err)
	for _, l := range links {
		id := r.ID(l)
		if r.met[id] {
			continue
		}
		r.met[id], more = true, true
		idp := r.idps[id.IDP]
		if idp == nil {
			idp = &linkIDP[L]{}
			r.idps[id.IDP], r.order = idp, append(r.order, idp)
		}
		idp.links = append(idp.links, l)
	}
	return more
}

// next is the provider that the next call goes to, nil when none has a link and a free place.
func (r *linkRun[L]) next() (idp *linkIDP[L]) {
	for _, i := range r.order {
		down := i.failed > 0 && !i.answered || i.failed >= linkCallsPerIDP
		free := i.calls == 0 || i.answered && i.calls < linkCallsPerIDP
		if len(i.links) > 0 && free && !down && (idp == nil || i.took < idp.took) {
			idp = i
		}
	}
	return idp
}

// ask checks l. The end of ctx does not cut it, linkTime does.
func (r *linkRun[L]) ask(ctx context.Context, idp *linkIDP[L], l L) (a linkAnswer[L]) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), linkTime)
	defer cancel()
	start := time.Now()
	defer func() { a.idp, a.link, a.took = idp, l, time.Since(start) }()
	defer notPanic(&a.err)
	a.err = r.Check(ctx, l)
	return a
}

func (r *linkRun[L]) take(a linkAnswer[L]) {
	a.idp.calls--
	a.idp.took += a.took
	if errors.Is(a.err, ErrNoAnswer) {
		a.idp.failed++
		return
	}
	a.idp.answered = true
	r.errs = append(r.errs, a.err)
	switch {
	case a.err == nil:
		a.idp.failed = 0
	case errors.Is(a.err, ErrNotSignedOut):
		a.idp.failed = 0
		r.busy = append(r.busy, a.link)
	default:
		a.idp.failed++
	}
}

// release makes the links due again that were not checked, linkCalls at once, also when the
// server stops. It returns the first error of each worker: a database that is away gives one
// for every link.
func (r *linkRun[L]) release(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), linkGiveBack)
	defer cancel()
	back := r.busy
	r.busy = nil
	for _, idp := range r.order {
		back, idp.links = append(back, idp.links...), nil
	}
	errs := make([]error, linkCalls)
	var wg sync.WaitGroup
	for w := range linkCalls {
		wg.Go(func() {
			defer notPanic(&errs[w])
			for i := w; i < len(back) && ctx.Err() == nil; i += linkCalls {
				errs[w] = cmp.Or(errs[w], r.Release(ctx, back[i]))
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
