package mysql

import (
	"cmp"
	"context"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// Nothing stops this parser, so a text waits for a place by its length and,
// past dearText, by its price.
const (
	// turnText is the length from which on it takes a turn.
	turnText = 4 << 10
	// dearText is the length from which on it takes one of the DearPlaces when
	// its price is over maxPrice. Up to it the slowest text found takes 50 ms
	// and 8 MiB.
	dearText = 24 << 10
)

// inPlace classifies sql in the one place of its person: on a turn, where the
// price of a long text is counted too, or in one of the DearPlaces. A client
// that leaves meanwhile keeps the place until the parse ends. Without a place
// in time the text is transient, over mostPrice it is opaque.
func inPlace(sql string, opt sqlclass.Options) sqlclass.Result {
	ctx, cancel := context.WithTimeout(cmp.Or(opt.Context, context.Background()), sqlclass.WaitLimit)
	defer cancel()
	r, dear := sqlclass.Transient(), false
	sqlclass.Turns.RunAlone(ctx, opt.Person, apart(func() {
		if dear = len(sql) > dearText && !within(mariaComments(sql), maxPrice); !dear {
			r = classifyWhole(sql)
		}
	}))
	if dear {
		sqlclass.DearPlaces.Run(ctx, opt.Person, apart(func() {
			if within(mariaComments(sql), mostPrice) {
				r = classifyWhole(sql)
			} else {
				r = fallback(sql)
			}
		}))
	}
	return r
}

// apart runs f on a goroutine of its own, whose stack goes with it: the lexer
// calls itself for every comment, and the goroutine of a session would keep
// what that took. A panic ends f only.
func apart(f func()) func() {
	return func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = recover() }()
			f()
		}()
		<-done
	}
}
