package pgconnector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

const waitText = "Waiting for moderator… https://ui.example.test/ee/moderation/1"

// gateWaits is a prepare that holds the session with each of msgs, as a
// gate that waits for moderators does, then lets Serve start it.
func gateWaits(msgs ...string) func(*proxy) {
	return func(p *proxy) {
		p.prepare = func(ctx context.Context, s *gateway.Session) error {
			for _, m := range msgs {
				if err := (Connector{}).GateWait(ctx, s, m); err != nil {
					return err
				}
			}
			if !s.GateHeld {
				return errors.New("GateWait did not mark the session held")
			}
			return nil
		}
	}
}

// startupMessages sends a StartupMessage of version with params to p and
// returns every message up to ReadyForQuery.
func startupMessages(t *testing.T, p *proxy, version uint32, params map[string]string) (*pgproto3.Frontend, []pgproto3.BackendMessage) {
	t.Helper()
	conn, err := net.Dial("tcp", p.addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	f := pgproto3.NewFrontend(conn, conn)
	f.Send(&pgproto3.StartupMessage{ProtocolVersion: version, Parameters: params})
	require.NoError(t, f.Flush())
	var got []pgproto3.BackendMessage
	for {
		msg, err := f.Receive()
		require.NoError(t, err)
		switch m := msg.(type) {
		case *pgproto3.NoticeResponse: // Receive reuses its messages
			c := *m
			got = append(got, &c)
		case *pgproto3.NegotiateProtocolVersion:
			got = append(got, &pgproto3.NegotiateProtocolVersion{NewestMinorProtocol: m.NewestMinorProtocol,
				UnrecognizedOptions: append([]string(nil), m.UnrecognizedOptions...)})
		default:
			got = append(got, msg)
		}
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			return f, got
		}
	}
}

// count is how many of msgs have the type of want.
func count[T pgproto3.BackendMessage](msgs []pgproto3.BackendMessage) (n int) {
	for _, m := range msgs {
		if _, ok := m.(T); ok {
			n++
		}
	}
	return n
}

// TestGateWaitNotice: GateWait twice → the client gets AuthenticationOk
// once, then each wait as a NOTICE "werbot: …" (pgconn hands both to
// OnNotice); Serve on the held session sends the rest of the start without
// a second AuthenticationOk and queries run. Ungated, the start is as before.
func TestGateWaitNotice(t *testing.T) {
	params := map[string]string{"user": "nobody", "database": "main"}
	plain := fakeProxy(t.Context(), t, answerQueries)
	_, msgs := startupMessages(t, plain, pgproto3.ProtocolVersion30, params)
	assert.Equal(t, 1, count[*pgproto3.AuthenticationOk](msgs), "positive control: ungated start")
	assert.Zero(t, count[*pgproto3.NoticeResponse](msgs))

	p := fakeProxy(t.Context(), t, answerQueries, gateWaits(waitText, "still "+waitText))
	_, msgs = startupMessages(t, p, pgproto3.ProtocolVersion30, params)
	require.IsType(t, &pgproto3.AuthenticationOk{}, msgs[0], "the wait comes after the login is accepted")
	assert.Equal(t, 1, count[*pgproto3.AuthenticationOk](msgs))
	require.Greater(t, len(msgs), 3)
	for i, want := range []string{"werbot: " + waitText, "werbot: still " + waitText} {
		n, ok := msgs[1+i].(*pgproto3.NoticeResponse)
		require.True(t, ok, "message %d: %T", 1+i, msgs[1+i])
		assert.Equal(t, [3]string{"NOTICE", "00000", want}, [3]string{n.Severity, n.Code, n.Message})
	}

	cfg, err := pgconn.ParseConfig(p.connectURL("main"))
	require.NoError(t, err)
	var notices []string
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { notices = append(notices, n.Message) }
	conn, err := pgconn.ConnectConfig(t.Context(), cfg)
	require.NoError(t, err)
	defer conn.Close(t.Context())
	assert.Equal(t, []string{"werbot: " + waitText, "werbot: still " + waitText}, notices)
	res, err := conn.Exec(t.Context(), "select 1").ReadAll()
	require.NoError(t, err)
	assert.Equal(t, "1", string(res[0].Rows[0][0]))
}

// TestGateRefuseError: a refusal, held or not, reaches pgconn.Connect as
// SQLSTATE 42501 "werbot: <text>"; no database login happens.
func TestGateRefuseError(t *testing.T) {
	const text = "moderation timed out: no moderator joined"
	for name, held := range map[string]bool{"held": true, "not held": false} {
		p := fakeProxy(t.Context(), t, answerQueries, func(p *proxy) {
			p.prepare = func(ctx context.Context, s *gateway.Session) error {
				if held {
					require.NoError(t, Connector{}.GateWait(ctx, s, waitText))
				}
				require.NoError(t, Connector{}.GateRefuse(ctx, s, text))
				return gateway.ErrDenied
			}
		})
		_, err := pgconn.Connect(t.Context(), p.connectURL("main"))
		pe := pgErr(t, err)
		assert.Equal(t, [3]string{"FATAL", "42501", "werbot: " + text}, [3]string{pe.Severity, pe.Code, pe.Message}, name)
		require.ErrorIs(t, p.serveErr(t), gateway.ErrDenied, name)
		assert.Zero(t, p.dials.Load(), "%s: no database login", name)
	}
}

// TestGateWaitProtocol32: a client asking for protocol 3.2 with an option
// gets NegotiateProtocolVersion (3.0 in full, the option unsupported) first,
// before any authentication message, as libpq requires: ungated from Serve,
// held from the first wait, which Serve then does not repeat. The session runs.
func TestGateWaitProtocol32(t *testing.T) {
	params := map[string]string{"user": "nobody", "database": "main", "_pq_.x": "1"}
	npv := &pgproto3.NegotiateProtocolVersion{NewestMinorProtocol: pgproto3.ProtocolVersion30, UnrecognizedOptions: []string{"_pq_.x"}}
	for name, c := range map[string]struct {
		opts []func(*proxy)
		head []string
	}{
		"ungated": {nil, []string{"NegotiateProtocolVersion", "AuthenticationOk", "ParameterStatus"}},
		"held":    {[]func(*proxy){gateWaits(waitText)}, []string{"NegotiateProtocolVersion", "AuthenticationOk", "NoticeResponse", "ParameterStatus"}},
	} {
		p := fakeProxy(t.Context(), t, answerQueries, c.opts...)
		f, msgs := startupMessages(t, p, pgproto3.ProtocolVersion32, params)
		got := kinds(msgs)
		require.GreaterOrEqual(t, len(got), len(c.head)+2, name)
		assert.Equal(t, c.head, got[:len(c.head)], "%s: the order the client sees", name)
		assert.Equal(t, []string{"BackendKeyData", "ReadyForQuery"}, got[len(got)-2:], name)
		assert.Equal(t, 1, count[*pgproto3.NegotiateProtocolVersion](msgs), name)
		assert.Equal(t, 1, count[*pgproto3.AuthenticationOk](msgs), name)
		assert.Equal(t, npv, msgs[0], name)
		f.Send(&pgproto3.Query{String: "select 1"})
		require.NoError(t, f.Flush())
		untilReady(t, f)
	}
}

// kinds are the message types of msgs in order.
func kinds(msgs []pgproto3.BackendMessage) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = strings.TrimPrefix(fmt.Sprintf("%T", m), "*pgproto3.")
	}
	return out
}

// TestPsqlShowsWaitNotice: psql prints the wait as a NOTICE and runs its
// query once Serve starts the session (libpq accepts a notice after
// AuthenticationOk); psql 18 asking for protocol 3.2 gets the downgrade it
// accepts, held or not.
func TestPsqlShowsWaitNotice(t *testing.T) {
	psql, err := exec.LookPath("psql")
	if err != nil {
		if os.Getenv("CI") == "" {
			t.Skip("psql is not installed")
		}
		t.Fatal("psql is required in CI")
	}
	cfg, secret := realPG(t)
	held := serveProxy(t.Context(), t, testResource(t, cfg), secret, gateWaits(waitText))
	ungated := serveProxy(t.Context(), t, testResource(t, cfg), secret)
	run := func(p *proxy, query string) string {
		t.Helper()
		url := "postgres://" + p.addr + "/" + cfg.GetDatabase() + "?sslmode=disable" + query
		var stderr bytes.Buffer
		cmd := exec.CommandContext(t.Context(), psql, url, "-X", "-A", "-t", "-c", "select 1") //nolint:gosec // the psql on PATH
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		require.NoError(t, err, stderr.String())
		assert.Equal(t, "1", strings.TrimSpace(string(out)), query)
		return stderr.String()
	}
	assert.Contains(t, run(held, ""), "NOTICE:  werbot: "+waitText)
	if !psql18(t, psql) {
		t.Log("psql before 18: no protocol 3.2 cases")
		return
	}
	assert.NotContains(t, run(ungated, "&max_protocol_version=3.2"), "NOTICE")
	assert.Contains(t, run(held, "&max_protocol_version=3.2"), "NOTICE:  werbot: "+waitText)
}

// psql18 reports whether psql is release 18 or later (max_protocol_version).
func psql18(t *testing.T, psql string) bool {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), psql, "--version").Output()
	require.NoError(t, err)
	f := strings.Fields(string(out)) // psql (PostgreSQL) 18.7 (Ubuntu …)
	if len(f) < 3 {
		return false
	}
	major, err := strconv.Atoi(strings.Split(f[2], ".")[0])
	return err == nil && major >= 18
}

// TestGateWaitNeedsPreSession: without the PreSession's StartupMessage
// GateWait sends nothing and does not hold the session.
func TestGateWaitNeedsPreSession(t *testing.T) {
	var out bytes.Buffer
	s := &gateway.Session{Stream: struct {
		io.Reader
		io.WriteCloser
	}{strings.NewReader(""), nopCloser{&out}}}
	require.ErrorIs(t, Connector{}.GateWait(t.Context(), s, waitText), errNoStartup)
	assert.False(t, s.GateHeld)
	assert.Zero(t, out.Len())
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }
