package dbproxy_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// Rules that come while a text waits for its class decide it, also when the
// session keeps a decision on the same classes.
func TestRulesOfTheWaitDecide(t *testing.T) {
	for name, tc := range map[string]struct {
		rule func(gateway.AccessRequest) gateway.Decision
		want dbproxy.Verdict
	}{
		"deny": {denyClasses("frozen", "", "read"),
			dbproxy.Verdict{Message: "frozen", Classes: []string{"read"}, PolicyIDs: []string{"command:r1"}}},
		"approval": {denyClasses("ask ops", "approval", "read"),
			dbproxy.Verdict{Obligations: []string{"approval"}, Message: "ask ops", Classes: []string{"read"}, PolicyIDs: []string{"command:r1"}}},
	} {
		for _, op := range []dbproxy.Op{
			query("waits"),
			{Kind: "parse", Text: "waits", Statement: "s1", DB: "app"},
			{Kind: "request", Text: "waits", DB: "app"},
		} {
			t.Run(name+" "+op.Kind, func(t *testing.T) {
				e := newEnv(rules)
				e.dialect.waits = map[string]func(){"waits": func() { e.pdp.set(tc.rule) }}
				g := e.guard(t)
				require.True(t, check(t, g, query("first")).Allow)
				assert.Equal(t, tc.want, check(t, g, op))
			})
		}
	}
}

// A session that ends while its text waits runs it no more, though the class
// came at that moment and the rules allow it.
func TestEndInTheWaitDenies(t *testing.T) {
	e := newEnv(rules)
	ctx, cancel := context.WithCancel(t.Context())
	e.dialect.waits = map[string]func(){"waits": cancel}
	g := e.guard(t)
	require.True(t, check(t, g, query("first")).Allow)
	v, err := g.Check(ctx, query("waits"))
	require.NoError(t, err)
	assert.Equal(t, dbproxy.Verdict{Classes: []string{"read"}, Message: "the session ended"}, v)
	assert.Empty(t, e.denials, "no rule denied it")
}

// The wait counts toward the age of a kept decision and of an approval.
func TestWaitAgesWhatWasDecided(t *testing.T) {
	wait := func() { time.Sleep(10 * time.Second) }
	t.Run("decision", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(rules)
			e.dialect.waits = map[string]func(){"waits": wait}
			g := e.guard(t)
			check(t, g, query("first"))
			time.Sleep(55 * time.Second)
			check(t, g, query("waits"))
			assert.Len(t, e.pdp.decisions(), 2)
		})
	})
	t.Run("approval", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, g := writeEnv(t)
			text := "update t set a = 2"
			busy := result(cWrite, nil, nil)
			busy.Transient = true // the execute asks for the class again
			e.dialect.res[text] = busy
			_, err := approve(t, g, dbproxy.Op{Kind: "parse", Text: text, Statement: "s1"}, func(string, string, time.Duration) error { return nil })
			require.NoError(t, err)
			exec := dbproxy.Op{Kind: "execute", Text: text, Statement: "s1"}
			require.True(t, check(t, g, exec).Allow)
			time.Sleep(10*time.Minute - 5*time.Second)
			e.dialect.waits = map[string]func(){text: wait}
			assert.Equal(t, []string{"approval"}, check(t, g, exec).Obligations)
		})
	})
}
