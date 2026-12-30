package pgconnector

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// longestDelay runs new statements on conn for d and is the time of the
// slowest, while the process collects garbage as a busy one.
func longestDelay(t *testing.T, conn *pgconn.PgConn, d time.Duration) time.Duration {
	t.Helper()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				runtime.GC()
			}
		}
	}()
	var longest time.Duration
	for end := time.Now().Add(d); time.Now().Before(end); {
		start := time.Now()
		time.Sleep(5 * time.Millisecond) // counts too: a process that stands still does not wake up
		_, err := conn.Exec(t.Context(), "select "+strconv.FormatInt(start.UnixNano(), 10)).ReadAll()
		require.NoError(t, err)
		longest = max(longest, time.Since(start))
	}
	return longest
}

// While a text of one person takes the parser seconds, the statements of
// another go on, checked by a rule or only logged. The end of the session ends
// the text too.
func TestCostlyTextLetsOthersWork(t *testing.T) {
	warm(t)
	for name, rule := range map[string]bool{"with a rule": true, "logged only": false} {
		t.Run(name, func(t *testing.T) {
			h := gateway.SessionHooks{}
			if rule {
				h, _ = newHooks(nil)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := fakeProxy(ctx, t, answerQueries, withHooks(h), func(p *proxy) {
				p.prepare = func(_ context.Context, s *gateway.Session) error { s.User.ID = uuid.New(); return nil }
			})
			other := clientOf(t, p, "main", nil, nil)
			_, f := rawClient(t, p)
			// A collection that began before the parser did would hide the wait.
			runtime.GC()
			defer debug.SetGCPercent(debug.SetGCPercent(-1))
			// No class cache knows it from an earlier run.
			f.Send(&pgproto3.Query{String: fmt.Sprintf("select %d%s", time.Now().UnixNano(), strings.Repeat("/**/", 16_000))})
			require.NoError(t, f.Flush())
			time.Sleep(100 * time.Millisecond) // the parser has it

			require.Less(t, longestDelay(t, other, 1500*time.Millisecond), 200*time.Millisecond)

			start := time.Now()
			cancel()
			_ = p.serveErr(t) // of one session,
			_ = p.serveErr(t) // and of the other
			require.Less(t, time.Since(start), 3*time.Second)
		})
	}
}

// A statement that waits for its classification when the session ends does not
// go to the database, though the policy would let it; its line has the whole
// text.
func TestWaitingStatementEndsWithTheSession(t *testing.T) {
	useDialect(t, untilTheEnd{})
	var got atomic.Int32 // queries the database gets
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h, r := newHooks(nil)
	r.pdp.rule = func(gateway.AccessRequest) gateway.Decision { return allow }
	p := fakeProxy(ctx, t, func(b *pgproto3.Backend) {
		for {
			msg, err := b.Receive()
			if err != nil {
				return
			}
			if _, ok := msg.(*pgproto3.Query); ok {
				got.Add(1)
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
				b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				_ = b.Flush()
			}
		}
	}, withHooks(h))
	_, f := rawClient(t, p)
	run := time.Now().UnixNano() // no class cache knows the texts from an earlier run
	send(t, f, &pgproto3.Query{String: fmt.Sprintf("select %d", run)})
	untilReady(t, f)
	require.EqualValues(t, 1, got.Load())

	text := fmt.Sprintf("select 'wait %d %s'", run, strings.Repeat("v", 5000))
	send(t, f, &pgproto3.Query{String: text})
	time.Sleep(200 * time.Millisecond)
	cancel()
	es := p.entries(t)
	require.EqualValues(t, 1, got.Load())
	require.Len(t, es, 2)
	require.Equal(t, []string{"deny", text}, []string{es[1].Decision, es[1].Text})
	require.Equal(t, []string{"opaque", "unclassified"}, es[1].Classes)
}

// A statement whose text got no class in time is opaque for the rules: one that
// names opaque keeps it from the database.
func TestLostClassMeetsTheRuleOnOpaque(t *testing.T) {
	useDialect(t, busy{})
	cfg, secret, owner := tableDB(t)
	for name, tc := range map[string]struct {
		decision gateway.Decision
		message  string
	}{
		"deny":     {gateway.Decision{Reasons: []string{"command:d"}}, "not allowed (opaque)"},
		"approval": {gateway.Decision{Obligations: []string{gateway.ObligationApproval}}, "approval denied"},
	} {
		t.Run(name, func(t *testing.T) {
			h, rec := newHooks(nil)
			rec.approveErr = gateway.ErrApprovalDenied
			rec.pdp.rule = func(r gateway.AccessRequest) gateway.Decision {
				if slices.Contains(r.Classes, "opaque") {
					return tc.decision
				}
				return allow
			}
			p := serveProxy(t.Context(), t, testResource(t, cfg), secret, withHooks(h))
			conn := clientOf(t, p, cfg.GetDatabase(), nil, nil)
			// No class cache knows it from an earlier test.
			_, err := conn.Exec(t.Context(), fmt.Sprintf("UPDATE t SET a = 2 WHERE id = 1 -- %d", time.Now().UnixNano())).ReadAll()
			require.Equal(t, "werbot: query denied: "+tc.message, pgErr(t, err).Message)
			require.Equal(t, "1", value(t, owner, "select a from t"))
			require.NoError(t, conn.Close(t.Context()))
			require.Equal(t, []string{"opaque"}, p.entries(t)[0].Classes)
		})
	}
}

// busy has no time for an UPDATE.
type busy struct{}

func (busy) Classify(text string, _ sqlclass.Options) sqlclass.Result {
	if strings.HasPrefix(text, "UPDATE") {
		return sqlclass.Transient()
	}
	return sqlclass.Result{Classes: []shellclass.Class{shellclass.Read}, Statements: 1}
}

// untilTheEnd classifies a text with "wait" when nobody needs it any more.
type untilTheEnd struct{}

func (untilTheEnd) Classify(text string, o sqlclass.Options) sqlclass.Result {
	if strings.Contains(text, "wait") {
		<-o.Context.Done()
		return sqlclass.Transient()
	}
	return sqlclass.Result{Classes: []shellclass.Class{shellclass.Read}, Statements: 1}
}
