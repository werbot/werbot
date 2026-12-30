package dbproxy_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// waitingDialect takes "costly" as a text that waits for its turn until its
// context ends.
type waitingDialect struct {
	fakeDialect
	persons []string
}

func (d *waitingDialect) Classify(text string, o sqlclass.Options) sqlclass.Result {
	d.persons = append(d.persons, o.Person)
	if text != "costly" {
		return d.fakeDialect.Classify(text, o)
	}
	<-o.Context.Done()
	return sqlclass.Transient()
}

// A text whose session ends while it waits for its classification is denied
// without the policy, which knows nothing about it; with nothing to wait for
// the same text is decided.
func TestCheckEndsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pdp := &fakePDP{version: "v1", profile: gateway.QueryProfile{Rules: true}} // allows everything
		d := &waitingDialect{}
		user := uuid.New()
		g := dbproxy.NewGuard(&gateway.Session{Recording: &spySink{}, User: gateway.User{ID: user}}, gateway.SessionHooks{PDP: pdp},
			dbproxy.GuardConfig{Type: "postgres", Cache: user.String(), Dialect: d})
		defer g.Close()
		assert.True(t, check(t, g, query("cheap")).Allow)

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		start := time.Now()
		v, err := g.Check(ctx, query("costly"))
		assert.NoError(t, err)
		assert.Equal(t, 3*time.Second, time.Since(start))
		assert.Equal(t, dbproxy.Verdict{Classes: []string{"opaque", "unclassified"}, Message: "the session ended"}, v)
		assert.Len(t, pdp.decisions(), 1)
		assert.Equal(t, []string{user.String(), user.String()}, d.persons)
	})
}

// A short text of the log that waits for its turn holds up the end of the
// session no longer than a second either, and its line says why it has no class.
func TestLogEndsWithTheSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &spySink{}
		g := dbproxy.NewGuard(&gateway.Session{Recording: sink}, gateway.SessionHooks{},
			dbproxy.GuardConfig{Type: "postgres", Cache: uuid.NewString(), Dialect: &waitingDialect{}})
		g.Log(dbproxy.Entry{Kind: "query", Text: "costly"})
		g.Log(dbproxy.Entry{Kind: "query", Text: "cheap"})
		time.Sleep(time.Minute)
		start := time.Now()
		g.Close()
		assert.Equal(t, time.Second, time.Since(start))
		for i, text := range []string{"costly", "cheap"} {
			assert.Equal(t, text, sink.entries[i].Text)
			assert.Equal(t, []string{"opaque", "unclassified"}, sink.entries[i].Classes)
		}
	})
}
