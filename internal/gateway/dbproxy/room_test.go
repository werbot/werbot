package dbproxy_test

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

func guardOf(person uuid.UUID, sink gateway.RecordingSink) *dbproxy.Guard {
	return dbproxy.NewGuard(&gateway.Session{User: gateway.User{ID: person}, Recording: sink}, gateway.SessionHooks{}, dbproxy.GuardConfig{Type: "postgres"})
}

// log logs n lines of size bytes to g and returns how many got through so far.
func log(g *dbproxy.Guard, n, size int) *atomic.Int32 {
	var logged atomic.Int32
	go func() {
		for range n {
			g.Log(dbproxy.Entry{Text: strings.Repeat("v", size)})
			logged.Add(1)
		}
	}()
	synctest.Wait()
	return &logged
}

func standing() *spySink { return &spySink{gate: make(chan struct{})} }

// The lines of all sessions of one person share the bytes that may wait. Each
// session has one line that needs none of them; another person has his own.
func TestSessionsOfAPersonShareTheirRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before, sinks := dbproxy.Rooms(), []*spySink{standing(), standing(), standing()}
		person := uuid.New()
		first, second, other := guardOf(person, sinks[0]), guardOf(person, sinks[1]), guardOf(uuid.New(), sinks[2])
		a, b, c := log(first, 20, 64<<10), log(second, 20, 64<<10), log(other, 20, 64<<10)
		assert.Equal(t, []int32{16, 1, 16}, []int32{a.Load(), b.Load(), c.Load()})

		sinks[0].gate <- struct{}{} // one line less is not yet room for the next: who was woken waits on
		synctest.Wait()
		assert.Equal(t, []int32{16, 1, 16}, []int32{a.Load(), b.Load(), c.Load()})
		close(sinks[0].gate) // the first writes its lines: the second goes on
		synctest.Wait()
		assert.Equal(t, []int32{20, 16, 16}, []int32{a.Load(), b.Load(), c.Load()})
		close(sinks[1].gate)
		close(sinks[2].gate)
		synctest.Wait()
		for i, g := range []*dbproxy.Guard{first, second, other} {
			g.Close()
			assert.Len(t, sinks[i].entries, 20)
		}
		assert.Equal(t, before, dbproxy.Rooms())
	})
}

// Short lines, as those of a pool of connections, take no room.
func TestShortLinesTakeNoRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		person, sinks := uuid.New(), []*spySink{standing(), standing()}
		first, second := guardOf(person, sinks[0]), guardOf(person, sinks[1])
		assert.EqualValues(t, 16, log(first, 20, 64<<10).Load())
		assert.EqualValues(t, 1, log(second, 1, 513).Load())
		assert.EqualValues(t, 1000, log(second, 1000, 512).Load())
		assert.Zero(t, log(second, 1, 513).Load())
		for i, g := range []*dbproxy.Guard{first, second} {
			close(sinks[i].gate)
			synctest.Wait()
			g.Close()
		}
	})
}

// A session whose recording stands, or fails, holds up no other of the same
// person, and a line longer than the whole room goes through.
func TestStandingSessionHoldsNoOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before, person, sink := dbproxy.Rooms(), uuid.New(), standing()
		stands, failed, works := guardOf(person, sink), guardOf(person, failingSink{}), &spySink{}
		g := guardOf(person, works)
		assert.EqualValues(t, 16, log(stands, 20, 64<<10).Load())
		assert.EqualValues(t, 20, log(failed, 20, 64<<10).Load())
		assert.EqualValues(t, 20, log(g, 20, 64<<10).Load())
		assert.EqualValues(t, 3, log(g, 3, 2<<20).Load())
		failed.Close()
		g.Close()
		assert.Len(t, works.entries, 23)
		assert.Equal(t, before+1, dbproxy.Rooms())
		close(sink.gate)
		synctest.Wait()
		stands.Close()
		assert.Len(t, sink.entries, 20)
		assert.Equal(t, before, dbproxy.Rooms())
	})
}

// Two sessions that both wait for more go on as soon as one line is written.
func TestTwoWaitingSessionsGoOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		person, sink := uuid.New(), standing()
		one, two := guardOf(person, sink), guardOf(person, sink)
		a, b := log(one, 3, 700<<10), log(two, 3, 700<<10)
		assert.Equal(t, []int32{1, 1}, []int32{a.Load(), b.Load()})
		for range 6 {
			sink.gate <- struct{}{}
			synctest.Wait()
		}
		assert.Equal(t, []int32{3, 3}, []int32{a.Load(), b.Load()})
		one.Close()
		two.Close()
	})
}

// The end of a session does not wait for the lines of another.
func TestEndedSessionWaitsForNoRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		person, sink, own := uuid.New(), standing(), standing()
		stands, g := guardOf(person, sink), guardOf(person, own)
		log(stands, 16, 64<<10)
		logged := log(g, 3, 64<<10)
		require.EqualValues(t, 1, logged.Load())
		start := time.Now()
		g.End()
		time.Sleep(time.Second)
		synctest.Wait()
		assert.EqualValues(t, 3, logged.Load())
		close(own.gate)
		g.Close()
		assert.Equal(t, time.Second, time.Since(start))
		assert.Len(t, own.entries, 3)
		close(sink.gate)
		stands.Close()
	})
}

// failingSink is a recording that takes no line.
type failingSink struct{ gateway.RecordingSink }

func (failingSink) Event(any) error { return errors.New("disk full") }
