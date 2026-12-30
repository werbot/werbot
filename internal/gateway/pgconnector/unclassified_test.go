package pgconnector

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// stuckDialect takes longer for the text it is than a session may take to end.
type stuckDialect string

func (d stuckDialect) Classify(text string, _ sqlclass.Options) sqlclass.Result {
	if text == string(d) {
		time.Sleep(20 * time.Second)
	}
	return sqlclass.Opaque()
}

// A text that takes the parser longer than the end of a session may take holds
// up neither the end nor the lines behind it, though the database side waits
// for the log.
func TestEndDoesNotWaitForAText(t *testing.T) {
	slow := fmt.Sprintf("select 'slow %d%s'", time.Now().UnixNano(), strings.Repeat("v", 4<<10)) // no class cache knows it from an earlier run
	useDialect(t, stuckDialect(slow))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := fakeProxy(ctx, t, answerQueries)
	conn, f := rawClient(t, p)
	go func() { _, _ = io.Copy(io.Discard, conn) }()
	f.Send(&pgproto3.Query{String: slow})
	const n = 1500 // more than the writer's buffer holds
	for i := range n {
		f.Send(&pgproto3.Query{String: fmt.Sprintf("select 'stuck %d'", i)})
	}
	require.NoError(t, f.Flush())
	time.Sleep(500 * time.Millisecond) // the buffer is full
	start := time.Now()
	cancel()
	es := p.entries(t)
	require.Less(t, time.Since(start), 4*time.Second)
	require.Len(t, es, n+1)
	require.Equal(t, slow, es[0].Text)
	require.Equal(t, []string{"opaque", "unclassified"}, es[0].Classes)
}

// Of the statements that wait when a session ends only those are classified
// that there is time for, however costly the texts, so that their lines do not
// hold up the end; the others say so. Each has its text, decision and error,
// without the credential, and its parameters only with record_params.
func TestUnansweredPastTheClassified(t *testing.T) {
	warm(t)
	const n = 600
	run := time.Now().UnixNano() // no class cache knows the texts from an earlier run
	for _, record := range []bool{true, false} {
		full := make(chan struct{})
		db := newFakeDB(t, nil, func(b *pgproto3.Backend, _ net.Conn, _ *pgproto3.StartupMessage) {
			if !fakeLogin(b) {
				return
			}
			got := 0
			fakeLoop(b, func(msg pgproto3.FrontendMessage) {
				if _, ok := msg.(*pgproto3.Execute); ok {
					if got++; got == n {
						close(full)
					}
				}
			})
		})
		cfg := &postgresv1.Config{Host: "127.0.0.1", Port: db.port, Database: "main", Username: "app", Sslmode: "disable", RecordParams: &record}
		p := serveProxy(t.Context(), t, testResource(t, cfg), passwordSecret(marker), withHooks(gateway.SessionHooks{Redact: passwordSecret(marker).Redact}))
		conn, f := rawClient(t, p)
		text := func(i int) string {
			return fmt.Sprintf("select %d, %d, '%s', %v, $1::text, 1%s", i, run, marker, record, strings.Repeat("+1", 1500)) // about 40 ms to classify
		}
		for i := range n {
			f.Send(&pgproto3.Parse{Query: text(i)})
			f.Send(&pgproto3.Bind{Parameters: [][]byte{[]byte("p " + marker)}})
			f.Send(&pgproto3.Execute{})
		}
		send(t, f, &pgproto3.Sync{})
		<-full
		start := time.Now()
		_ = conn.Close()

		es := p.entries(t)
		require.Less(t, time.Since(start), 5*time.Second)
		require.Len(t, es, n)
		classified := 0
		for i, e := range es {
			line := fmt.Sprint(e)
			if strings.Contains(line, marker) {
				t.Fatalf("the credential is in line %d", i)
			}
			require.Equal(t, passwordSecret(marker).Redact(text(i)), e.Text)
			require.Equal(t, []string{"allow", noReply}, []string{e.Decision, e.Error})
			require.Len(t, e.Params, map[bool]int{true: 1, false: 0}[record])
			switch e.Classes[0] {
			case "read":
				require.Equal(t, i, classified, "the first ones")
				classified++
			default:
				require.Equal(t, []string{"opaque", "unclassified"}, e.Classes)
			}
		}
		require.Positive(t, classified)
		require.Less(t, classified, n)
	}
}
