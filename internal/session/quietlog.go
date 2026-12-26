package session

import (
	"context"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	quietFor  = time.Minute
	quietKeys = 10_000 // the most failures a quietLog knows
)

// quietLog writes a failure that repeats once a minute for each organization and
// message to the default log. The next line has in suppressed how many were left out,
// whose causes nobody reads: an own bucket that is away fails each chunk that waits
// for it. The cause is no part of what repeats, since the bucket writes it. The zero
// value is ready to use.
type quietLog struct {
	mu   sync.Mutex
	last map[quietKey]quietLine
}

type quietKey struct {
	orgID uuid.UUID
	msg   string
}

// quietLine is when the last line was written and how many came after it.
type quietLine struct {
	at         time.Time
	suppressed int
}

func (q *quietLog) log(ctx context.Context, level slog.Level, orgID uuid.UUID, msg string, args ...any) {
	suppressed, ok := q.pass(quietKey{orgID, msg})
	if !ok {
		return
	}
	args = append([]any{"org_id", orgID}, args...)
	if suppressed > 0 {
		args = append(args, "suppressed", suppressed)
	}
	slog.Log(ctx, level, msg, args...)
}

// pass reports whether a line of key is due, and how many were left out before it.
// Without room for one more key every line is.
func (q *quietLog) pass(key quietKey) (suppressed int, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	old := func(l quietLine) bool { return now.Sub(l.at) >= quietFor }
	line, known := q.last[key]
	if known && !old(line) {
		line.suppressed++
		q.last[key] = line
		return 0, false
	}
	if !known && len(q.last) >= quietKeys {
		maps.DeleteFunc(q.last, func(_ quietKey, l quietLine) bool { return old(l) })
		if len(q.last) >= quietKeys {
			return 0, true
		}
	}
	if q.last == nil {
		q.last = map[quietKey]quietLine{}
	}
	q.last[key] = quietLine{at: now}
	return line.suppressed, true
}
