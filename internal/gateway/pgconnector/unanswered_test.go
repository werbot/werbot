package pgconnector

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// noReply is the error of a line whose operation got no whole reply.
const noReply = "no reply"

// said is what a line says of its operation.
type said struct{ kind, decision, text, params, err string }

func allSaid(es []dbproxy.Entry) []said {
	var out []said
	for _, e := range es {
		out = append(out, said{e.Kind, e.Decision, e.Text, strings.Join(e.Params, ","), e.Error})
	}
	return out
}

// heldSQL is a statement the database runs longer than the test's session lasts.
const heldSQL = "select pg_sleep(2)"

// Each operation without a whole reply has one line, in order, whatever ends
// the session; those with a reply are as ever.
func TestUnansweredOperations(t *testing.T) {
	extended := func(sql string, params ...[]byte) []pgproto3.FrontendMessage {
		return []pgproto3.FrontendMessage{&pgproto3.Parse{Query: sql}, &pgproto3.Bind{Parameters: params},
			&pgproto3.Describe{ObjectType: 'P'}, &pgproto3.Execute{}}
	}
	cases := map[string]struct {
		msgs   []pgproto3.FrontendMessage
		params bool
		want   []said
	}{
		"simple": {msgs: []pgproto3.FrontendMessage{&pgproto3.Query{String: heldSQL}},
			want: []said{{"query", "allow", heldSQL, "", noReply}}},
		"simple, several": {msgs: []pgproto3.FrontendMessage{&pgproto3.Query{String: heldSQL}, &pgproto3.Query{String: "select 1"}, &pgproto3.Query{String: "select 2"}},
			want: []said{{"query", "allow", heldSQL, "", noReply}, {"query", "allow", "select 1", "", noReply}, {"query", "allow", "select 2", "", noReply}}},
		"extended": {msgs: append(extended("select pg_sleep(2), $1::text", []byte("v")), &pgproto3.Sync{}), params: true,
			want: []said{{"execute", "allow", "select pg_sleep(2), $1::text", "v", noReply}}},
		"extended without record_params": {msgs: append(extended("select pg_sleep(2), $1::text", []byte("v")), &pgproto3.Sync{}),
			want: []said{{"execute", "allow", "select pg_sleep(2), $1::text", "", noReply}}},
		"extended, several": {msgs: append(append(extended(heldSQL), extended("select 1")...), &pgproto3.Sync{}),
			want: []said{{"execute", "allow", heldSQL, "", noReply}, {"execute", "allow", "select 1", "", noReply}}},
	}
	for name, tc := range cases {
		for how, end := range map[string]func(conn net.Conn, cancel context.CancelFunc){
			"the client leaves":    func(conn net.Conn, _ context.CancelFunc) { _ = conn.Close() },
			"the session is ended": func(_ net.Conn, cancel context.CancelFunc) { cancel() },
		} {
			t.Run(name+", "+how, func(t *testing.T) {
				cfg, secret := realPG(t)
				cfg.RecordParams = &tc.params
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p := serveProxy(ctx, t, testResource(t, cfg), secret)
				conn, f := rawLogin(t, p, cfg.GetDatabase())
				send(t, f, &pgproto3.Query{String: "select 0"})
				untilReady(t, f)
				send(t, f, tc.msgs...)
				time.Sleep(300 * time.Millisecond) // the database runs the first
				end(conn, cancel)
				require.Equal(t, append([]said{{"query", "allow", "select 0", "", ""}}, tc.want...), allSaid(p.entries(t)))
			})
		}
	}
}

// A database that breaks off told the running statement why; the one behind it
// has no reply.
func TestUnansweredWhenTheDatabaseEnds(t *testing.T) {
	cfg, secret := realPG(t)
	p := serveProxy(t.Context(), t, testResource(t, cfg), secret)
	_, f := rawLogin(t, p, cfg.GetDatabase())
	const end = "select pg_terminate_backend(pg_backend_pid())"
	send(t, f, &pgproto3.Query{String: end}, &pgproto3.Query{String: "select 1"})
	require.Equal(t, []said{{"query", "allow", end, "", "57P01: terminating connection due to administrator command"},
		{"query", "allow", "select 1", "", noReply}}, allSaid(p.entries(t)))
}

// A client that says goodbye gets every line with its reply, once.
func TestTerminateWaitsForTheReplies(t *testing.T) {
	cfg, secret := realPG(t)
	p := serveProxy(t.Context(), t, testResource(t, cfg), secret)
	_, f := rawLogin(t, p, cfg.GetDatabase())
	send(t, f, &pgproto3.Query{String: "select pg_sleep(0.3)"}, &pgproto3.Query{String: "select 1"}, &pgproto3.Terminate{})
	require.Equal(t, []said{{"query", "allow", "select pg_sleep(0.3)", "", ""}, {"query", "allow", "select 1", "", ""}}, allSaid(p.entries(t)))
}

// silentProxy serves a fake database that answers nothing after the login but
// what on sends.
func silentProxy(t *testing.T, on func(b *pgproto3.Backend, msg pgproto3.FrontendMessage), opts ...func(*proxy)) *proxy {
	t.Helper()
	return fakeProxy(t.Context(), t, func(b *pgproto3.Backend) {
		fakeLoop(b, func(msg pgproto3.FrontendMessage) {
			if on != nil {
				on(b, msg)
				_ = b.Flush()
			}
		})
	}, opts...)
}

// What the database said before the end stays: an error, the skip of the
// messages after a failed one, the rows that came.
func TestUnansweredAfterPartOfTheReply(t *testing.T) {
	fail := &pgproto3.ErrorResponse{Severity: "ERROR", Code: "22012", Message: "division by zero"}
	cases := map[string]struct {
		on   func(b *pgproto3.Backend, msg pgproto3.FrontendMessage)
		msgs []pgproto3.FrontendMessage
		want []said
		rows int64
	}{
		"a query failed": {
			on:   func(b *pgproto3.Backend, _ pgproto3.FrontendMessage) { b.Send(fail) },
			msgs: []pgproto3.FrontendMessage{&pgproto3.Query{String: "select 1/0"}},
			want: []said{{"query", "allow", "select 1/0", "", "22012: division by zero"}},
		},
		"a batch failed": {
			on: func(b *pgproto3.Backend, msg pgproto3.FrontendMessage) {
				if p, ok := msg.(*pgproto3.Parse); ok && p.Query == "select 1/0" {
					b.Send(fail)
				}
			},
			msgs: []pgproto3.FrontendMessage{&pgproto3.Parse{Query: "select 1/0"}, &pgproto3.Bind{}, &pgproto3.Execute{}, &pgproto3.Sync{}, &pgproto3.Query{String: "select 2"}},
			want: []said{{"parse", "allow", "select 1/0", "", "22012: division by zero"}, {"query", "allow", "select 2", "", noReply}},
		},
		"rows came": {
			on: func(b *pgproto3.Backend, _ pgproto3.FrontendMessage) {
				b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("1")}})
				b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("2")}})
			},
			msgs: []pgproto3.FrontendMessage{&pgproto3.Query{String: "select n from t"}},
			want: []said{{"query", "allow", "select n from t", "", noReply}}, rows: 2,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := silentProxy(t, tc.on)
			conn, f := rawClient(t, p)
			send(t, f, tc.msgs...)
			time.Sleep(200 * time.Millisecond)
			require.NoError(t, conn.(*net.TCPConn).CloseWrite()) // no reset for what it did not read
			es := p.entries(t)
			require.Equal(t, tc.want, allSaid(es))
			assert.Equal(t, tc.rows, es[len(es)-1].Rows)
		})
	}
}

// A refused operation that waits behind an unanswered one has its one line, as
// refused; one refused at once is not written again.
func TestUnansweredBeforeADenial(t *testing.T) {
	warm(t)
	h, _ := newHooks(nil)
	const denial = "42501: werbot: query denied: "
	p := silentProxy(t, nil, withHooks(h))
	conn, f := rawClient(t, p)
	send(t, f, &pgproto3.Query{String: "drop table a"})
	untilReady(t, f)
	send(t, f, &pgproto3.Query{String: "select 1"}, &pgproto3.Query{String: "drop table b"}, &pgproto3.Parse{Query: "drop table c"}, &pgproto3.Sync{})
	time.Sleep(200 * time.Millisecond)
	_ = conn.Close()
	got := allSaid(p.entries(t))
	for i := range got {
		if text, ok := strings.CutPrefix(got[i].err, denial); ok {
			require.NotEmpty(t, text)
			got[i].err = denial
		}
	}
	require.Equal(t, []said{{"query", "deny", "drop table a", "", denial}, {"query", "allow", "select 1", "", noReply},
		{"query", "deny", "drop table b", "", denial}, {"parse", "deny", "drop table c", "", denial}}, got)
}

// A COPY the session may not run is refused also when its end never came.
func TestUnansweredRefusedCopy(t *testing.T) {
	p := silentProxy(t, func(b *pgproto3.Backend, msg pgproto3.FrontendMessage) {
		if _, ok := msg.(*pgproto3.Query); ok {
			b.Send(&pgproto3.CopyOutResponse{})
		}
	}, restricted)
	conn, f := rawClient(t, p)
	send(t, f, &pgproto3.Query{String: "copy t to stdout"})
	time.Sleep(200 * time.Millisecond)
	_ = conn.Close()
	require.Equal(t, []said{{kind: "cancel"}, {"query", "deny", "copy t to stdout", "", "42501: " + copyDeniedText}}, allSaid(p.entries(t)))
}

// The session's credential is in no such line.
func TestUnansweredRedacted(t *testing.T) {
	record := true
	cfg, secret := realPG(t)
	cfg.RecordParams = &record
	p := serveProxy(t.Context(), t, testResource(t, cfg), secret, withHooks(gateway.SessionHooks{Redact: passwordSecret(marker).Redact}))
	conn, f := rawLogin(t, p, cfg.GetDatabase())
	send(t, f, &pgproto3.Parse{Query: "select pg_sleep(2), '" + marker + "', $1::text"}, &pgproto3.Bind{Parameters: [][]byte{[]byte(marker)}}, &pgproto3.Execute{}, &pgproto3.Sync{})
	time.Sleep(200 * time.Millisecond)
	_ = conn.Close()
	es := p.entries(t)
	require.Len(t, es, 1)
	require.Equal(t, noReply, es[0].Error)
	require.Len(t, es[0].Params, 1)
	if strings.Contains(es[0].Text+es[0].Params[0], marker) {
		t.Fatal("the credential is in the line")
	}
}

// panicAfter is a stream whose read after the one that got a query panics.
type panicAfter struct {
	io.ReadWriteCloser
	got bool
}

func (s *panicAfter) Read(b []byte) (int, error) {
	if s.got {
		panic("fault injected")
	}
	n, err := s.ReadWriteCloser.Read(b)
	s.got = bytes.Contains(b[:n], []byte("select 1"))
	return n, err
}

// A relay that panics leaves no operation without its line.
func TestUnansweredAfterPanic(t *testing.T) {
	got := make(chan any, 1)
	p := silentProxy(t, nil, func(p *proxy) {
		p.prepare = func(ctx context.Context, s *gateway.Session) error {
			s.Stream = &panicAfter{ReadWriteCloser: s.Stream}
			func() {
				defer func() { got <- recover() }()
				_ = Connector{}.Serve(ctx, s)
			}()
			return io.EOF // served: the proxy stops here
		}
	})
	_, f := rawClient(t, p)
	send(t, f, &pgproto3.Query{String: "select 1"})
	select {
	case v := <-got:
		require.NotNil(t, v)
	case <-time.After(5 * time.Second):
		t.Fatal("no panic")
	}
	require.Equal(t, []said{{"query", "allow", "select 1", "", noReply}}, allSaid(p.rec.Entries()))
}

// An approved write of an agent runs on a connection of its own: it has its
// line too when the session, or the database, ends before the reply.
func TestUnansweredApprovedWrite(t *testing.T) {
	warm(t)
	for want, before := range map[string]string{
		noReply: "begin; select * from t for update", // the write waits for this lock
		"57P01: terminating connection due to administrator command": `
			create function quit() returns trigger language plpgsql as 'begin perform pg_terminate_backend(pg_backend_pid()); return null; end';
			create trigger quit before update on t execute function quit()`,
	} {
		cfg, ro, rw, owner := agentDB(t)
		_, err := owner.Exec(t.Context(), before).ReadAll()
		require.NoError(t, err)
		h, rec := newHooks(agentLimits())
		rec.cred = rw
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := serveProxy(ctx, t, testResource(t, cfg), ro, withHooks(h))
		_, f := rawLogin(t, p, cfg.GetDatabase())
		send(t, f, &pgproto3.Query{String: update})
		if want == noReply {
			require.Eventually(t, func() bool {
				return value(t, owner, "select count(*) from pg_locks where not granted and pg_backend_pid() = any(pg_blocking_pids(pid))") == "1"
			}, 5*time.Second, 20*time.Millisecond)
			cancel()
		}
		require.Equal(t, []said{{"query", "allow", update, "", want}}, allSaid(p.entries(t)))
	}
}
